package chat

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/mylxsw/aidea-server/pkg/ai/anthropic"
	"github.com/mylxsw/aidea-server/pkg/misc"
	"github.com/mylxsw/asteria/log"
	"github.com/mylxsw/go-utils/ternary"
	"github.com/sashabaranov/go-openai"
)

type AnthropicChat struct {
	ai *anthropic.Anthropic
}

func NewAnthropicChat(ai *anthropic.Anthropic) *AnthropicChat {
	return &AnthropicChat{ai: ai}
}

func (chat *AnthropicChat) initRequest(req Request) (anthropic.MessageRequest, error) {
	if err := req.ValidateTools(); err != nil {
		return anthropic.MessageRequest{}, err
	}
	if err := req.RestoreTools(context.Background()); err != nil {
		return anthropic.MessageRequest{}, err
	}
	req.Model = strings.TrimPrefix(req.Model, "Anthropic:")

	var systemMessage string
	var contextMessages []anthropic.Message

	for _, msg := range req.Messages {
		if msg.Role == "tool" {
			id, _ := splitCallID(msg.ToolCallID)
			text := msg.textContent()
			result := anthropic.MessageContent{Type: "tool_result", ToolUseID: id, Content: &text}
			n := len(contextMessages)
			if n > 0 && contextMessages[n-1].Role == "user" {
				contextMessages[n-1].Content = append(contextMessages[n-1].Content, result)
			} else {
				contextMessages = append(contextMessages, anthropic.Message{Role: "user", Content: []anthropic.MessageContent{result}})
			}
			continue
		}
		if msg.Role == "system" {
			if msg.Content != "" {
				systemMessage = msg.Content
			}
		} else {
			if msg.MultipartContents != nil {
				contents := make([]anthropic.MessageContent, 0)
				for _, ct := range msg.MultipartContents {
					item := anthropic.MessageContent{Type: ternary.If(ct.Type == "text", "text", "image")}
					if ct.Type == "text" {
						item.Text = ct.Text
					} else if ct.ImageURL != nil {
						imageMimeType, err := misc.Base64ImageMediaType(ct.ImageURL.URL)
						if err != nil {
							log.F(log.M{"url": ct.ImageURL.URL}).Errorf("parse image mime type failed: %v", err)
							return anthropic.MessageRequest{}, err
						}

						item.Source = anthropic.NewImageSource(
							imageMimeType,
							misc.RemoveImageBase64Prefix(ct.ImageURL.URL),
						)
					}

					contents = append(contents, item)
				}

				contextMessages = append(contextMessages, anthropic.Message{
					Role:    msg.Role,
					Content: contents,
				})
			} else if msg.Content != "" || len(msg.ToolCalls) == 0 {
				contextMessages = append(contextMessages, anthropic.NewTextMessage(msg.Role, msg.Content))
			} else {
				contextMessages = append(contextMessages, anthropic.Message{Role: msg.Role})
			}
			current := &contextMessages[len(contextMessages)-1]
			// Reinsert the actual arguments at their original tool positions.
			if len(msg.ToolCalls) > 0 {
				if blocks := req.restored[msg.ToolCalls[0].ID].Blocks; len(blocks) > 0 {
					current.Content = slices.Clone(blocks)
					n := 0
					for i, b := range current.Content {
						if b.Type != "tool_use" {
							continue
						}
						call := msg.ToolCalls[n]
						args, err := toolArguments(call)
						if err != nil {
							return anthropic.MessageRequest{}, err
						}
						current.Content[i].Name = call.Function.Name
						current.Content[i].Input = args
						n++
					}
					continue
				}
			}
			for _, call := range msg.ToolCalls {
				id, sig := splitCallID(call.ID)
				if sig != "" {
					if strings.TrimSpace(msg.ReasoningContent) == "" {
						return anthropic.MessageRequest{}, invalidRequest("legacy signed Claude call requires reasoning_content")
					}
					current.Content = append([]anthropic.MessageContent{{Type: "thinking", Thinking: copyPtr(&msg.ReasoningContent), Signature: sig}}, current.Content...)
				}
				args, err := toolArguments(call)
				if err != nil {
					return anthropic.MessageRequest{}, err
				}
				current.Content = append(current.Content, anthropic.MessageContent{Type: "tool_use", ID: id, Name: call.Function.Name, Input: args})
			}
		}
	}

	res := anthropic.MessageRequest{
		Model:     anthropic.Model(req.Model),
		Messages:  contextMessages,
		MaxTokens: 20000,
	}

	if req.Temperature > 0 {
		res.Temperature = req.Temperature
	}

	for _, t := range req.Tools {
		if t.Function == nil {
			return res, fmt.Errorf("missing tool function")
		}
		schema := t.Function.Parameters
		if schema == nil {
			schema = map[string]string{"type": "object"}
		}
		res.Tools = append(res.Tools, anthropic.Tool{Name: t.Function.Name, Description: t.Function.Description, InputSchema: schema})
	}
	mode, name := req.choice()
	if len(req.Tools) > 0 && (req.ToolChoice != nil || req.ParallelToolCalls != nil) {
		if mode == "required" {
			mode = "any"
		} else if mode == "function" {
			mode = "tool"
		}
		res.ToolChoice = &anthropic.ToolChoice{Type: mode, Name: name, DisableParallel: mode != "none" && req.ParallelToolCalls != nil && !*req.ParallelToolCalls}
	}
	// Manual thinking is incompatible with forced tool use on the Messages API.
	if req.EnableReasoning() && (mode == "auto" || mode == "none") {
		res.Thinking = &anthropic.Thinking{Type: "enabled", BudgetTokens: req.thinkingBudget()}
		if req.AgentRequest() {
			res.Temperature = 0
		}
	}
	if systemMessage != "" {
		res.System = systemMessage
	}

	return res, nil
}

func (chat *AnthropicChat) Chat(ctx context.Context, req Request) (*Response, error) {
	r, err := chat.initRequest(req)
	if err != nil {
		return nil, err
	}

	res, err := chat.ai.Chat(ctx, r)
	if err != nil {
		return nil, err
	}

	if res.Error != nil && res.Error.Type != "" {
		return nil, fmt.Errorf("anthropic ai chat error: [%s] %s", res.Error.Type, res.Error.Message)
	}

	ret := Response{Text: res.Text(), FinishReason: anthropicFinish(res.StopReason)}
	var replay claudeReplay
	for _, block := range res.Content {
		if block.Thinking != nil {
			ret.ReasoningContent += *block.Thinking
		}
		replay.start(block)
		if block.Type == "tool_use" {
			ret.ToolCalls = append(ret.ToolCalls, ToolCall{ID: block.ID, Type: "function", Function: openai.FunctionCall{Name: block.Name, Arguments: string(block.Input)}})
		}
	}
	if len(ret.ToolCalls) > 0 && ret.ToolCalls[0].ID != "" {
		id, err := req.replay.save(ctx, ret.ToolCalls[0].ID, nativeReplay{Blocks: replay.blocks})
		if err != nil {
			return nil, err
		}
		ret.ToolCalls[0].ID = id
	}
	if res.Usage != nil {
		ret.InputTokens = res.Usage.InputTokens
		ret.OutputTokens = res.Usage.OutputTokens
	}

	return &ret, nil
}

func (chat *AnthropicChat) ChatStream(ctx context.Context, req Request) (<-chan Response, error) {
	r, err := chat.initRequest(req)
	if err != nil {
		return nil, err
	}

	stream, err := chat.ai.ChatStream(ctx, r)
	if err != nil {
		return nil, err
	}

	res := make(chan Response)
	go func() {
		defer close(res)
		// Anthropic indexes all blocks. OpenAI indexes only tool calls.
		indexes := make(map[int]int)
		pending := make(map[int]bool)
		var replay claudeReplay
		var ref string
		standard := req.OpenAIProtocol || req.AgentRequest()
		for event := range stream {
			// V2 allocates a frame ID for every response, including empty ones.
			if !standard && event.Error == nil && event.Type != "content_block_delta" && event.Type != "message_delta" {
				continue
			}
			r := Response{Text: event.Text(), ReasoningContent: event.Thinking(), StreamEnd: event.Type == "message_stop"}
			if standard && event.Block != nil {
				r.Text += event.Block.Text
				if event.Block.Thinking != nil {
					r.ReasoningContent += *event.Block.Thinking
				}
			}
			if standard {
				replay.add(event)
			}
			if event.Error != nil {
				r.Error, r.ErrorCode = event.Error.Message, event.Error.Type
			}
			if event.Message != nil && event.Message.Usage != nil {
				r.InputTokens = event.Message.Usage.InputTokens
				r.OutputTokens = event.Message.Usage.OutputTokens
			}
			if event.Usage != nil {
				r.OutputTokens = event.Usage.OutputTokens
			}
			if block := event.Block; block != nil && block.Type == "tool_use" {
				idx := len(indexes)
				indexes[event.Index] = idx
				args := ""
				if len(block.Input) > 0 && string(block.Input) != "{}" {
					args = string(block.Input)
				}
				pending[event.Index] = args == ""
				id := block.ID
				if standard && idx == 0 && id != "" {
					ref = replayID(id)
					id = ref
				}
				r.ToolCalls = []ToolCall{{Index: &idx, ID: id, Type: "function", Function: openai.FunctionCall{Name: block.Name, Arguments: args}}}
			}
			if d := event.Delta; d != nil {
				r.FinishReason = anthropicFinish(d.StopReason)
				if idx, ok := indexes[event.Index]; ok && d.PartialJSON != "" {
					pending[event.Index] = false
					r.ToolCalls = []ToolCall{{Index: &idx, Function: openai.FunctionCall{Arguments: d.PartialJSON}}}
				}
			}
			if event.Type == "content_block_stop" && pending[event.Index] {
				idx := indexes[event.Index]
				r.ToolCalls = []ToolCall{{Index: &idx, Function: openai.FunctionCall{Arguments: "{}"}}}
			}
			// Commit the replay before publishing a terminal event. A truncated
			// stream can never yield a usable reference.
			if ref != "" && (r.StreamEnd || r.FinishReason != "") {
				if err := req.replay.put(ctx, ref, nativeReplay{Blocks: replay.blocks}); err != nil {
					r = Response{ErrorCode: "replay_error", Error: "cannot store tool replay data"}
				}
				ref = ""
			}
			select {
			case <-ctx.Done():
				return
			case res <- r:
			}
		}
	}()
	return res, nil
}

func anthropicFinish(reason string) string {
	switch reason {
	case "tool_use":
		return "tool_calls"
	case "end_turn", "stop_sequence":
		return "stop"
	case "max_tokens":
		return "length"
	}
	return reason
}

func (chat *AnthropicChat) MaxContextLength(model string) int {
	// https://docs.anthropic.com/claude/reference/selecting-a-model
	// 这里减掉 4000 用于输出
	if model == string(anthropic.ModelClaudeInstant) {
		return 100000 - 4096
	}

	return 200000 - 4096
}

// A thinking block's signature can itself be fragmented. Keep block boundaries
// and interleaved text, independent of the flattened client reasoning display.
type claudeReplay struct {
	blocks             []anthropic.MessageContent
	index              int
	content, signature strings.Builder
}

func (p *claudeReplay) start(b anthropic.MessageContent) {
	p.content.Reset()
	p.signature.Reset()
	switch b.Type {
	case "tool_use":
		// Arguments are echoed by the client, only the position and ID are needed.
		b = anthropic.MessageContent{Type: b.Type, ID: b.ID}
	case "thinking":
		b.Thinking = copyPtr(b.Thinking)
		if b.Thinking != nil {
			p.content.WriteString(*b.Thinking)
		}
		p.signature.WriteString(b.Signature)
	case "text":
		p.content.WriteString(b.Text)
	}
	p.blocks = append(p.blocks, b)
}

func (p *claudeReplay) add(e anthropic.MessageStreamResponse) {
	if e.Block != nil {
		p.start(*e.Block)
		p.index = e.Index
	}
	if e.Delta == nil || e.Type != "content_block_delta" {
		return
	}
	d := e.Delta
	var typ string
	switch d.Type {
	case "thinking_delta", "signature_delta":
		typ = "thinking"
	case "text_delta":
		typ = "text"
	default:
		return
	}
	if len(p.blocks) == 0 || p.index != e.Index {
		p.index = e.Index
		p.start(anthropic.MessageContent{Type: typ})
	}
	b := &p.blocks[len(p.blocks)-1]
	if typ == "thinking" {
		if d.Type == "thinking_delta" && d.Thinking != nil {
			p.content.WriteString(*d.Thinking)
			text := p.content.String()
			b.Thinking = &text
		}
		p.signature.WriteString(d.Signature)
		b.Signature = p.signature.String()
	} else {
		p.content.WriteString(d.Text)
		b.Text = p.content.String()
	}
}
