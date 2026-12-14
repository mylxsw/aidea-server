package chat

import (
	"context"
	"errors"
	"strings"

	openai2 "github.com/mylxsw/aidea-server/pkg/ai/openai"
	"github.com/mylxsw/aidea-server/pkg/misc"
	"github.com/mylxsw/aidea-server/pkg/uploader"
	"github.com/mylxsw/asteria/log"
	"github.com/mylxsw/go-utils/array"
	"github.com/sashabaranov/go-openai"
)

type OpenAIChat struct {
	oai openai2.Client
}

func NewOpenAIChat(oai openai2.Client) *OpenAIChat {
	return &OpenAIChat{oai: oai}
}

func completionRequest(req Request) openai.ChatCompletionRequest {
	var systemMessages []openai.ChatCompletionMessage
	var contextMessages []openai.ChatCompletionMessage

	for _, msg := range req.Messages {
		m := openai.ChatCompletionMessage{
			Role:             msg.Role,
			Content:          msg.Content,
			ToolCallID:       nativeID(msg.ToolCallID),
			Name:             msg.Name,
			ReasoningContent: msg.ReasoningContent,
		}
		for _, c := range msg.ToolCalls {
			m.ToolCalls = append(m.ToolCalls, openai.ToolCall{ID: nativeID(c.ID), Type: c.Type, Function: c.Function})
		}
		if len(msg.MultipartContents) > 0 {
			m.Content = ""
			m.MultiContent = array.Map(msg.MultipartContents, func(item *MultipartContent, _ int) openai.ChatMessagePart {
				ret := openai.ChatMessagePart{
					Text: item.Text,
					Type: openai.ChatMessagePartType(item.Type),
				}
				if item.Type == "image_url" && item.ImageURL != nil {
					url := item.ImageURL.URL
					if strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "https://") {
						encoded, err := uploader.DownloadRemoteFileAsBase64(context.TODO(), item.ImageURL.URL)
						if err == nil {
							url = encoded
						} else {
							log.With(err).Errorf("download remote image failed: %s", item.ImageURL.URL)
						}
					} else {
						imageMimeType, err := misc.Base64ImageMediaType(url)
						if err == nil {
							url = misc.AddImageBase64Prefix(misc.RemoveImageBase64Prefix(url), imageMimeType)
						}
					}

					ret.ImageURL = &openai.ChatMessageImageURL{
						URL:    url,
						Detail: openai.ImageURLDetail(item.ImageURL.Detail),
					}
				}

				return ret
			})
		}

		if msg.Role == "system" {
			systemMessages = append(systemMessages, m)
		} else {
			contextMessages = append(contextMessages, m)
		}
	}

	messages := append(systemMessages, contextMessages...)
	r := openai.ChatCompletionRequest{
		Tools:           req.Tools,
		ToolChoice:      req.ToolChoice,
		ReasoningEffort: req.ReasoningEffort,
		Model:           req.Model,
		Messages:        messages,
		MaxTokens:       req.MaxTokens,
		Temperature:     float32(req.Temperature),
	}
	if req.ParallelToolCalls != nil {
		r.ParallelToolCalls = *req.ParallelToolCalls
	}
	if req.Stream {
		r.StreamOptions = req.StreamOptions
	}
	if req.AgentRequest() && (strings.HasPrefix(req.Model, "o3") || strings.HasPrefix(req.Model, "o1")) {
		r.MaxCompletionTokens, r.MaxTokens, r.Temperature = r.MaxTokens, 0, 0
	}
	return r
}

func completionError(err error) error {
	if strings.Contains(err.Error(), "content management policy") {
		return ErrContentFilter
	}
	return err
}

func (r *Response) appendChoice(content, reasoningContent, reasoning string, calls []openai.ToolCall, finish openai.FinishReason) {
	r.Text += content
	if reasoningContent == "" {
		reasoningContent = reasoning
	}
	r.ReasoningContent += reasoningContent
	for _, c := range calls {
		r.ToolCalls = append(r.ToolCalls, ToolCall(c))
	}
	if finish != "" {
		r.FinishReason = string(finish)
	}
}

func (r *Response) setUsage(u *Usage) {
	if u != nil {
		r.Usage = u
		r.InputTokens = u.PromptTokens
		r.OutputTokens = u.CompletionTokens
	}
}

type completeFunc func(context.Context, openai.ChatCompletionRequest) (openai.ChatCompletionResponse, error)

func checkCompletionTools(req openai.ChatCompletionRequest) error {
	if len(req.Tools) > 0 || req.ToolChoice != nil {
		return checkModelTools(req.Model, true)
	}
	for _, m := range req.Messages {
		if m.Role == "tool" || len(m.ToolCalls) > 0 {
			return checkModelTools(req.Model, true)
		}
	}
	return nil
}

func complete(ctx context.Context, req openai.ChatCompletionRequest, send completeFunc) (*Response, error) {
	if err := checkCompletionTools(req); err != nil {
		return nil, err
	}
	req.StreamOptions = nil
	data, err := send(ctx, req)
	if err != nil {
		return nil, completionError(err)
	}
	r := &Response{}
	r.setUsage(&data.Usage)
	if len(data.Choices) > 0 {
		if len(data.Choices) != 1 || data.Choices[0].Index != 0 {
			return nil, openai2.ErrUnexpectedChoices
		}
		choice := data.Choices[0]
		m := choice.Message
		r.appendChoice(m.Content, m.ReasoningContent, m.Reasoning, m.ToolCalls, choice.FinishReason)
	}
	return r, nil
}

type reasoningMode int

const (
	legacyText reasoningMode = iota
	legacyDeepSeek
	legacyRouter
	standardReasoning
)

func (req Request) reasoningMode(legacy reasoningMode) reasoningMode {
	if req.OpenAIProtocol || req.AgentRequest() {
		return standardReasoning
	}
	return legacy
}

type streamFunc func(context.Context, openai.ChatCompletionRequest) (<-chan openai2.ChatStreamResponse, error)

func completeStream(ctx context.Context, req openai.ChatCompletionRequest, mode reasoningMode, send streamFunc) (<-chan Response, error) {
	if err := checkCompletionTools(req); err != nil {
		return nil, err
	}
	req.Stream = true
	if mode != standardReasoning {
		ctx = openai2.LegacyStreamContext(ctx)
	}
	stream, err := send(ctx, req)
	if err != nil {
		return nil, completionError(err)
	}
	if stream == nil {
		return nil, errors.New("missing OpenAI response stream")
	}
	out := make(chan Response)
	go func() {
		defer close(out)
		for {
			var data openai2.ChatStreamResponse
			var ok bool
			select {
			case <-ctx.Done():
				return
			case data, ok = <-stream:
				if !ok {
					return
				}
			}
			if data.Done && mode != standardReasoning {
				continue
			}
			r := Response{Error: data.ErrorMessage, ErrorCode: data.Code, StreamEnd: data.Done}
			if chunk := data.ChatResponse; chunk != nil {
				r.setUsage(chunk.Usage)
				r.PromptReported, r.CompletionReported = data.PromptReported, data.CompletionReported
				choice, err := openai2.SingleStreamChoice(chunk.Choices)
				if err != nil {
					r = Response{ErrorCode: "INVALID_CHOICES", Error: err.Error()}
				} else if choice != nil {
					d := choice.Delta
					// V2 consumed exactly one vendor-specific field, or none.
					if mode != legacyDeepSeek && mode != standardReasoning {
						d.ReasoningContent = ""
					}
					if mode != legacyRouter && mode != standardReasoning {
						d.Reasoning = ""
					}
					r.appendChoice(d.Content, d.ReasoningContent, d.Reasoning, d.ToolCalls, choice.FinishReason)
				}
			}
			select {
			case <-ctx.Done():
				return
			case out <- r:
			}
			if r.ErrorCode != "" {
				return
			}
		}
	}()
	return out, nil
}

func (chat *OpenAIChat) initRequest(req Request) openai.ChatCompletionRequest {
	req.Model = strings.TrimPrefix(req.Model, "openai:")
	return completionRequest(req)
}

func (chat *OpenAIChat) Chat(ctx context.Context, req Request) (*Response, error) {
	return complete(ctx, chat.initRequest(req), chat.oai.CreateChatCompletion)
}

func (chat *OpenAIChat) ChatStream(ctx context.Context, req Request) (<-chan Response, error) {
	req.Stream = true
	return completeStream(ctx, chat.initRequest(req), req.reasoningMode(legacyText), chat.oai.ChatStream)
}

func (chat *OpenAIChat) MaxContextLength(model string) int {
	return openai2.ModelMaxContextSize(model)
}
