package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/mylxsw/aidea-server/pkg/ai/chat"
	openaiHelper "github.com/mylxsw/aidea-server/pkg/ai/openai"
	"github.com/mylxsw/aidea-server/pkg/ai/streamwriter"
	"github.com/mylxsw/aidea-server/pkg/misc"
)

// Keep the V2 control stream separate. A completion has one stable ID and
// finish chunk, followed by an optional usage-only chunk and StreamWriter's DONE.
type completion struct {
	ID      string             `json:"id"`
	Object  string             `json:"object"`
	Created int64              `json:"created"`
	Model   string             `json:"model"`
	Choices []completionChoice `json:"choices"`
	Usage   *chat.Usage        `json:"usage,omitempty"`
}

type completionChoice struct {
	Index        int              `json:"index"`
	Delta        *completionDelta `json:"delta,omitempty"`
	Message      *chat.Message    `json:"message,omitempty"`
	FinishReason *string          `json:"finish_reason"`
}

type completionDelta struct {
	Role      string          `json:"role,omitempty"`
	Content   string          `json:"content,omitempty"`
	Reasoning string          `json:"reasoning_content,omitempty"`
	Calls     []chat.ToolCall `json:"tool_calls,omitempty"`
}

// The explicit header also covers tool-free V3 turns where the request
// would otherwise be indistinguishable from the legacy app protocol.
func (ctl *OpenAIController) configureCompletion(req *chat.Request, sw *streamwriter.StreamWriter, protocol string) {
	req.OpenAIProtocol = ctl.apiMode || req.AgentRequest() || protocol == "openai"
	// The independent endpoint historically streamed when stream was absent.
	if ctl.apiMode && !req.StreamSpecified && protocol != "openai" && !req.AgentRequest() {
		req.Stream = true
	}
	if req.OpenAIProtocol {
		sw.SetOpenAI(req.Stream)
	}
}

// Providers may report cumulative input and output counters separately.
func mergeUsage(result *chat.Response, part chat.Response) {
	u := part.Usage
	if u != nil {
		if result.Usage == nil {
			result.Usage = &chat.Usage{}
		}
		if part.PromptReported || u.PromptTokens > 0 {
			part.InputTokens = u.PromptTokens
		}
		if part.CompletionReported || u.CompletionTokens > 0 {
			part.OutputTokens = u.CompletionTokens
		}
	}
	prompt := part.PromptReported || part.InputTokens > 0
	completion := part.CompletionReported || part.OutputTokens > 0
	if prompt {
		result.InputTokens, result.PromptReported = part.InputTokens, true
	}
	if completion {
		result.OutputTokens, result.CompletionReported = part.OutputTokens, true
	}
	if result.Usage == nil {
		return
	}

	// A total from an earlier frame no longer describes the updated split.
	if prompt || completion {
		result.Usage.TotalTokens = 0
	}
	if u != nil {
		if u.TotalTokens > 0 {
			result.Usage.TotalTokens = u.TotalTokens
		}
		if u.PromptTokensDetails != nil {
			result.Usage.PromptTokensDetails = u.PromptTokensDetails
		}
		if u.CompletionTokensDetails != nil {
			result.Usage.CompletionTokensDetails = u.CompletionTokensDetails
		}
	}
	result.Usage.PromptTokens = result.InputTokens
	result.Usage.CompletionTokens = result.OutputTokens
	if result.PromptReported && result.CompletionReported {
		result.Usage.TotalTokens = result.InputTokens + result.OutputTokens
	}
}

func completionUsage(req *chat.Request, r chat.Response) *chat.Usage {
	u := chat.Usage{PromptTokens: r.InputTokens, CompletionTokens: r.OutputTokens}
	if r.Usage != nil {
		u = *r.Usage
	}
	// Some providers send only one counter. Prefer a reported split, then
	// derive the missing side from the total before using a local estimate.
	if !r.PromptReported && u.PromptTokens == 0 {
		if u.TotalTokens > 0 && u.TotalTokens >= u.CompletionTokens && (r.CompletionReported || u.CompletionTokens > 0) {
			u.PromptTokens = u.TotalTokens - u.CompletionTokens
		} else {
			u.PromptTokens, _ = req.InputTokenCount()
			if u.TotalTokens > 0 {
				u.PromptTokens = min(u.PromptTokens, u.TotalTokens)
			}
		}
	}
	if !r.CompletionReported && u.CompletionTokens == 0 {
		if u.TotalTokens > 0 && u.TotalTokens >= u.PromptTokens {
			u.CompletionTokens = u.TotalTokens - u.PromptTokens
		} else {
			u.CompletionTokens, _ = chat.MessageTokenCount(chat.Messages{assistantMessage(r)}, req.Model)
		}
	}
	if u.TotalTokens == 0 || ((r.PromptReported || u.PromptTokens > 0) && (r.CompletionReported || u.CompletionTokens > 0)) {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	return &u
}

func assistantMessage(r chat.Response) chat.Message {
	return chat.Message{Role: "assistant", Content: r.Text, ReasoningContent: r.ReasoningContent, ToolCalls: r.ToolCalls}
}

func finishReason(r chat.Response) string {
	if r.FinishReason != "" {
		return r.FinishReason
	}
	if len(r.ToolCalls) > 0 {
		return "tool_calls"
	}
	return "stop"
}

func validAnswer(r chat.Response) error {
	if len(r.ToolCalls) == 0 {
		if r.FinishReason == "tool_calls" {
			return errors.New("upstream finished without tool calls")
		}
		if strings.TrimSpace(r.Text) == "" && r.FinishReason != "content_filter" {
			return ErrChatResponseEmpty
		}
		return nil
	}
	ids := map[string]bool{}
	for _, call := range r.ToolCalls {
		args := strings.TrimSpace(call.Function.Arguments)
		if call.ID == "" || ids[call.ID] || call.Function.Name == "" || call.Type != "function" || !strings.HasPrefix(args, "{") || !json.Valid([]byte(args)) {
			return errors.New("incomplete upstream tool call")
		}
		ids[call.ID] = true
	}
	return nil
}

func hasOutput(r chat.Response) bool {
	return r.Text != "" || len(r.ToolCalls) > 0 || r.ReasoningContent != "" || r.FinishReason == "content_filter"
}

// Accumulate arguments linearly for billing, without buffering the client stream.
type toolFragments struct {
	name, arguments strings.Builder
}

func mergeToolDelta(result *chat.Response, fragments map[int]*toolFragments, calls []chat.ToolCall) error {
	for i := range calls {
		call := &calls[i]
		if call.Index == nil {
			idx := i
			call.Index = &idx
		}
		idx := *call.Index
		if idx < 0 || idx > len(result.ToolCalls) {
			return errors.New("invalid upstream tool index")
		}
		if idx == len(result.ToolCalls) {
			result.ToolCalls = append(result.ToolCalls, chat.ToolCall{})
			fragments[idx] = &toolFragments{}
		}
		full := &result.ToolCalls[idx]
		if call.ID != "" {
			full.ID = call.ID
		}
		if call.Type != "" {
			full.Type = call.Type
		}
		f := fragments[idx]
		f.name.WriteString(call.Function.Name)
		f.arguments.WriteString(call.Function.Arguments)
		full.Function.Name = f.name.String()
		full.Function.Arguments = f.arguments.String()
	}
	return nil
}

// Retry only failures starting a request and genuinely empty replies.
// A protocol failure after opening the stream is terminal, even before
// the first visible delta.
func completionStartError(err error) error {
	if errors.Is(err, chat.ErrInvalidRequest) || errors.Is(err, chat.ErrContentFilter) || errors.Is(err, openaiHelper.ErrUnexpectedChoices) {
		return err
	}
	return errors.Join(ErrChatShouldRetry, err)
}

func forwardCompletion(ctx context.Context, client chat.Chat, req *chat.Request, sw *streamwriter.StreamWriter) (chat.Response, error) {
	event := completion{ID: "chatcmpl-" + misc.ShortUUID(), Created: time.Now().Unix(), Model: req.Model, Object: "chat.completion"}
	upstream := req.Clone().Purification()
	if !req.Stream {
		r, err := client.Chat(ctx, upstream)
		if err != nil {
			return chat.Response{}, completionStartError(err)
		}
		if r == nil {
			return chat.Response{}, ErrChatResponseEmpty
		}
		if err := validAnswer(*r); err != nil {
			return chat.Response{}, err
		}
		reason, msg := finishReason(*r), assistantMessage(*r)
		event.Choices = []completionChoice{{Message: &msg, FinishReason: &reason}}
		event.Usage = completionUsage(req, *r)
		return *r, sw.WriteStream(event)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := client.ChatStream(ctx, upstream)
	if err != nil {
		return chat.Response{}, completionStartError(err)
	}
	event.Object = "chat.completion.chunk"
	var result chat.Response
	fragments := map[int]*toolFragments{}
	var text, reasoning strings.Builder
	var received, sent, completed bool
	defer func() {
		if sent && !completed {
			sw.Abort()
		}
	}()
	timer := time.NewTimer(600 * time.Second)
	defer timer.Stop()
	for {
		var part chat.Response
		var ok bool
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-timer.C:
			return result, ErrChatResponseGapTimeout
		case part, ok = <-stream:
		}
		if !ok {
			break
		}
		received = true
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(60 * time.Second)
		if part.ErrorCode != "" || part.Error != "" {
			return result, errors.New("upstream stream failed")
		}
		hasDelta := part.Text != "" || part.ReasoningContent != "" || len(part.ToolCalls) > 0
		hasUsage := part.Usage != nil || part.InputTokens > 0 || part.OutputTokens > 0
		trailer := !hasDelta && part.FinishReason == "" && (part.StreamEnd || hasUsage)
		if result.StreamEnd || (result.FinishReason != "" && !trailer) {
			return result, errors.New("unexpected data after upstream finish")
		}
		switch part.FinishReason {
		case "":
		case "stop", "length", "tool_calls", "content_filter", "function_call":
			result.FinishReason = part.FinishReason
		default:
			return result, errors.New("invalid upstream finish reason")
		}
		mergeUsage(&result, part)
		result.StreamEnd = part.StreamEnd
		if !hasDelta {
			continue
		}

		text.WriteString(part.Text)
		reasoning.WriteString(part.ReasoningContent)
		result.Text, result.ReasoningContent = text.String(), reasoning.String()
		if err := mergeToolDelta(&result, fragments, part.ToolCalls); err != nil {
			return result, err
		}
		delta := completionDelta{Content: part.Text, Reasoning: part.ReasoningContent, Calls: part.ToolCalls}
		if !sent {
			delta.Role = "assistant"
			sent = true
		}
		event.Choices = []completionChoice{{Delta: &delta}}
		if err := sw.WriteStream(event); err != nil {
			return result, err
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if received && result.FinishReason == "" && !result.StreamEnd {
		return result, io.ErrUnexpectedEOF
	}
	if err := validAnswer(result); err != nil {
		return result, err
	}
	reason := finishReason(result)
	event.Choices = []completionChoice{{Delta: &completionDelta{}, FinishReason: &reason}}
	if err := sw.WriteStream(event); err != nil {
		return result, err
	}
	if result.Usage != nil || result.InputTokens > 0 || result.OutputTokens > 0 || (req.StreamOptions != nil && req.StreamOptions.IncludeUsage) {
		event.Choices = []completionChoice{}
		event.Usage = completionUsage(req, result)
		if err := sw.WriteStream(event); err != nil {
			return result, err
		}
	}
	completed = true
	return result, nil
}
