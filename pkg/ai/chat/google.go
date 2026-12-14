package chat

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mylxsw/aidea-server/pkg/ai/google"
	"github.com/mylxsw/aidea-server/pkg/misc"
	"github.com/mylxsw/aidea-server/pkg/uploader"
	"github.com/mylxsw/asteria/log"
	"github.com/mylxsw/go-utils/ternary"
	"github.com/sashabaranov/go-openai"
)

type GoogleChat struct {
	gai *google.GoogleAI
}

func NewGoogleChat(gai *google.GoogleAI) *GoogleChat {
	return &GoogleChat{gai: gai}
}

func (chat *GoogleChat) initRequest(req Request) (*google.Request, error) {
	if err := req.ValidateTools(); err != nil {
		return nil, err
	}
	if err := req.RestoreTools(context.Background()); err != nil {
		return nil, err
	}
	req.Messages = req.Messages.Fix()

	var systemMessages Messages
	var contextMessages Messages

	for _, m := range req.Messages {
		if m.Role == "system" {
			systemMessages = append(systemMessages, m)
		} else {
			contextMessages = append(contextMessages, m)
		}
	}

	contextMessages = contextMessages.Fix()
	googleReq := google.Request{}
	if req.AgentRequest() {
		for _, m := range systemMessages {
			if googleReq.SystemInstruction == nil {
				googleReq.SystemInstruction = &google.Message{}
			}
			googleReq.SystemInstruction.Parts = append(googleReq.SystemInstruction.Parts, google.MessagePart{Text: m.Content})
		}
		if len(req.Tools) > 0 {
			var tools google.Tool
			for _, t := range req.Tools {
				if t.Function == nil {
					return nil, fmt.Errorf("missing tool function")
				}
				tools.FunctionDeclarations = append(tools.FunctionDeclarations, google.Declaration{Name: t.Function.Name, Description: t.Function.Description, Parameters: t.Function.Parameters})
			}
			googleReq.Tools = []google.Tool{tools}
			if req.ToolChoice != nil {
				mode, name := req.choice()
				cfg := google.CallingConfig{Mode: strings.ToUpper(mode)}
				if mode == "required" || mode == "function" {
					cfg.Mode = "ANY"
				}
				if name != "" {
					cfg.Allowed = []string{name}
				}
				googleReq.ToolConfig = &google.ToolConfig{Calling: cfg}
			}
		}
		if req.ReasoningEffort != "" {
			googleReq.GenerationConfig = &google.GenerationConfig{ThinkingConfig: &google.ThinkingConfig{Budget: req.thinkingBudget(), IncludeThoughts: req.EnableReasoning()}}
		}
	} else if len(systemMessages) > 0 {
		systemMessage := systemMessages[0]
		finalSystemMessages := make(Messages, 0)

		systemMessage.Role = "user"
		finalSystemMessages = append(
			finalSystemMessages,
			systemMessage,
			Message{
				Role:    "assistant",
				Content: "好的",
			},
		)

		contextMessages = append(finalSystemMessages, contextMessages...)
	}

	// ValidateTools guarantees a contiguous set of unique results. Gemini
	// matches calls without native IDs by position, even for identical names.
	var calls []ToolCall
	var results map[string]json.RawMessage
	for _, msg := range contextMessages {
		if msg.Role == "tool" {
			text := msg.textContent()
			data := json.RawMessage(strings.TrimSpace(text))
			if len(data) == 0 || data[0] != '{' || !json.Valid(data) {
				data, _ = json.Marshal(map[string]string{"result": text})
			}
			results[msg.ToolCallID] = data
			if len(results) == len(calls) {
				parts := make([]google.MessagePart, 0, len(calls))
				for _, call := range calls {
					id, _ := geminiID(call.ID)
					parts = append(parts, google.MessagePart{FunctionResponse: &google.FunctionResponse{ID: id, Name: call.Function.Name, Response: results[call.ID]}})
				}
				googleReq.Contents = append(googleReq.Contents, google.Message{Role: google.RoleUser, Parts: parts})
			}
			continue
		}
		contents := make([]google.MessagePart, 0)
		if len(msg.MultipartContents) == 0 && msg.Content != "" {
			contents = append(contents, google.MessagePart{
				Text: msg.Content,
			})
		} else {
			for _, ct := range msg.MultipartContents {
				if ct.Text != "" {
					contents = append(contents, google.MessagePart{
						Text: ct.Text,
					})
				} else if ct.ImageURL != nil {
					if strings.HasPrefix(ct.ImageURL.URL, "http://") || strings.HasPrefix(ct.ImageURL.URL, "https://") {
						encoded, mimeType, err := uploader.DownloadRemoteFileAsBase64Raw(context.TODO(), ct.ImageURL.URL, true)
						if err == nil {
							contents = append(contents, google.MessagePart{
								InlineData: &google.MessagePartInlineData{
									MimeType: mimeType,
									Data:     encoded,
								},
							})
						} else {
							log.With(err).Errorf("download remote image failed: %s", ct.ImageURL.URL)
						}
					} else {
						data, mimeType, err := misc.DecodeBase64ImageWithMime(ct.ImageURL.URL)
						if err == nil {
							contents = append(contents, google.MessagePart{
								InlineData: &google.MessagePartInlineData{
									MimeType: mimeType,
									Data:     base64.StdEncoding.EncodeToString(data),
								},
							})
						}
					}
				}
			}
		}

		calls = msg.ToolCalls
		if len(calls) > 0 {
			results = make(map[string]json.RawMessage, len(calls))
		}
		for _, c := range calls {
			if c.Function.Name == "" {
				return nil, fmt.Errorf("missing function name for tool call")
			}
			args, err := toolArguments(c)
			if err != nil {
				return nil, err
			}
			id, sig := geminiID(c.ID)
			if state, ok := req.restored[c.ID]; ok {
				sig = state.Signature
			}
			contents = append(contents, google.MessagePart{FunctionCall: &google.FunctionCall{ID: id, Name: c.Function.Name, Args: args}, Signature: sig})
		}
		googleReq.Contents = append(googleReq.Contents, google.Message{
			Role:  ternary.IfElse(msg.Role == "user", google.RoleUser, google.RoleModel),
			Parts: contents,
		})
	}

	return &googleReq, nil
}

func (chat *GoogleChat) Chat(ctx context.Context, req Request) (*Response, error) {
	googleReq, err := chat.initRequest(req)
	if err != nil {
		return nil, err
	}

	res, err := chat.gai.Chat(ctx, req.Model, *googleReq)
	if err != nil {
		return nil, err
	}

	r := req.geminiResponse(ctx, *res, nil)
	if r.ErrorCode != "" {
		return nil, fmt.Errorf("gemini: %s", r.Error)
	}
	return &r, nil
}

func (chat *GoogleChat) ChatStream(ctx context.Context, req Request) (<-chan Response, error) {
	googleReq, err := chat.initRequest(req)
	if err != nil {
		return nil, err
	}

	stream, err := chat.gai.ChatStream(ctx, req.Model, *googleReq)
	if err != nil {
		return nil, err
	}

	res := make(chan Response)
	go func() {
		defer close(res)
		index := 0
		for data := range stream {
			r := req.geminiResponse(ctx, data, &index)
			if !req.OpenAIProtocol && !req.AgentRequest() {
				r.Text = data.String()
				r.ReasoningContent = ""
			}
			select {
			case <-ctx.Done():
				return
			case res <- r:
			}
			if r.ErrorCode != "" {
				return
			}
		}
	}()
	return res, nil
}

func geminiID(id string) (string, string) {
	key, sig := splitCallID(id)
	if strings.HasPrefix(key, "aidea_call_") {
		key = ""
	}
	return key, sig
}

func (req Request) geminiResponse(ctx context.Context, data google.Response, index *int) Response {
	if data.Error != nil {
		return Response{Error: data.Error.Message, ErrorCode: data.Error.Status}
	}
	var r Response
	if u := data.Usage; u != nil {
		r.setUsage(&Usage{PromptTokens: u.Prompt, CompletionTokens: u.Candidates + u.Thoughts, TotalTokens: u.Total})
	}
	for _, c := range data.Candidates {
		for _, p := range c.Content.Parts {
			if p.Thought {
				r.ReasoningContent += p.Text
			} else {
				r.Text += p.Text
			}
			if f := p.FunctionCall; f != nil {
				id := f.ID
				if id == "" {
					id = "aidea_call_" + misc.ShortUUID()
				}
				args := string(f.Args)
				if args == "" {
					args = "{}"
				}
				id, err := req.replay.save(ctx, id, nativeReplay{Signature: p.Signature})
				if err != nil {
					return Response{ErrorCode: "replay_error", Error: "cannot store tool replay data"}
				}
				call := ToolCall{ID: id, Type: "function", Function: openai.FunctionCall{Name: f.Name, Arguments: args}}
				if index != nil {
					call.Index = copyPtr(index)
					(*index)++
				}
				r.ToolCalls = append(r.ToolCalls, call)
			}
		}
		switch c.FinishReason {
		case "STOP":
			r.FinishReason = "stop"
			if len(r.ToolCalls) > 0 || (index != nil && *index > 0) {
				r.FinishReason = "tool_calls"
			}
		case "MAX_TOKENS":
			r.FinishReason = "length"
		case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT":
			r.FinishReason = "content_filter"
		default:
			r.FinishReason = strings.ToLower(c.FinishReason)
		}
	}
	return r
}

func (chat *GoogleChat) MaxContextLength(model string) int {
	switch model {
	case google.ModelGeminiProVision: // 32K
		return 12000
	case google.ModelGeminiPro:
		return 30000
	}

	return 4000
}
