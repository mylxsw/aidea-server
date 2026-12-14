package chat

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/sashabaranov/go-openai"
)

type Tool = openai.Tool
type StreamOptions = openai.StreamOptions
type Usage = openai.Usage

// Unlike the SDK's ToolCall, a continuation must not emit an empty type.
type ToolCall struct {
	Index    *int                `json:"index,omitempty"`
	ID       string              `json:"id,omitempty"`
	Type     openai.ToolType     `json:"type,omitempty"`
	Function openai.FunctionCall `json:"function"`
}

// Accept both OpenAI content arrays and the legacy multipart_content field.
func (m *Message) UnmarshalJSON(data []byte) error {
	type plain Message
	var v struct {
		plain
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*m = Message(v.plain)
	if len(v.Content) > 0 {
		if v.Content[0] == '[' {
			if err := json.Unmarshal(v.Content, &m.MultipartContents); err != nil {
				return err
			}
		} else if err := json.Unmarshal(v.Content, &m.Content); err != nil {
			return err
		}
	}
	for _, part := range m.MultipartContents {
		if part == nil || (part.Type == "image_url" && part.ImageURL == nil) {
			return errors.New("invalid multipart content")
		}
	}
	return nil
}

func (ms Messages) hasTools() bool {
	return slices.ContainsFunc(ms, func(m Message) bool { return m.Role == "tool" || len(m.ToolCalls) > 0 })
}

func (req Request) AgentRequest() bool {
	return len(req.Tools) > 0 || req.ToolChoice != nil || req.ParallelToolCalls != nil ||
		req.ReasoningEffort != "" || req.StreamOptions != nil || req.Messages.hasTools()
}

func copyPtr[T any](v *T) *T {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func cloneJSON(v any) any {
	switch x := v.(type) {
	case map[string]any:
		result := make(map[string]any, len(x))
		for k, v := range x {
			result[k] = cloneJSON(v)
		}
		return result
	case []any:
		result := make([]any, len(x))
		for i, v := range x {
			result[i] = cloneJSON(v)
		}
		return result
	case json.RawMessage:
		return slices.Clone(x)
	}
	return v
}

func (req Request) Clone() Request {
	req.Flags = slices.Clone(req.Flags)
	req.Messages = slices.Clone(req.Messages)
	for i := range req.Messages {
		m := &req.Messages[i]
		m.ToolCalls = slices.Clone(m.ToolCalls)
		for j := range m.ToolCalls {
			m.ToolCalls[j].Index = copyPtr(m.ToolCalls[j].Index)
		}
		m.MultipartContents = slices.Clone(m.MultipartContents)
		for j, p := range m.MultipartContents {
			part := *p
			part.ImageURL = copyPtr(p.ImageURL)
			part.FileURL = copyPtr(p.FileURL)
			m.MultipartContents[j] = &part
		}
	}
	req.Tools = slices.Clone(req.Tools)
	for i, t := range req.Tools {
		if f := copyPtr(t.Function); f != nil {
			f.Parameters = cloneJSON(f.Parameters)
			req.Tools[i].Function = f
		}
	}
	req.ToolChoice = cloneJSON(req.ToolChoice)
	req.ParallelToolCalls = copyPtr(req.ParallelToolCalls)
	req.StreamOptions = copyPtr(req.StreamOptions)
	return req
}

func (m Message) toolContext() string {
	extra := m.Name + m.ToolCallID + m.ReasoningContent
	if len(m.ToolCalls) > 0 {
		data, _ := json.Marshal(m.ToolCalls)
		extra += string(data)
	}
	return extra
}

func (req Request) toolTokens() (int, error) {
	if len(req.Tools) == 0 && req.ToolChoice == nil {
		return 0, nil
	}
	data, err := json.Marshal([]any{req.Tools, req.ToolChoice})
	if err != nil {
		return 0, err
	}
	return TextTokenCount(string(data), req.Model)
}

func (req Request) InputTokenCount() (int, error) {
	n, err := MessageTokenCount(req.Messages, req.Model)
	if err != nil {
		return 0, err
	}
	extra, err := req.toolTokens()
	return n + extra, err
}

func (req Request) choice() (mode, name string) {
	if s, ok := req.ToolChoice.(string); ok {
		return s, ""
	}
	if req.ToolChoice != nil {
		var choice openai.ToolChoice
		data, _ := json.Marshal(req.ToolChoice)
		if json.Unmarshal(data, &choice) == nil && choice.Function.Name != "" {
			return "function", choice.Function.Name
		}
	}
	return "auto", ""
}

func (req Request) thinkingBudget() int {
	switch req.ReasoningEffort {
	case "off", "none":
		return 0
	case "minimal":
		return 1024
	case "low":
		return 2048
	case "medium":
		return 8192
	default:
		return 16000
	}
}

// The client echoes opaque IDs. Carry native signatures across the local tool
// round without storing provider state or adding fields to the client protocol.
func signedCallID(id, signature string) string {
	if signature == "" {
		return id
	}
	return id + ".sig." + base64.RawURLEncoding.EncodeToString([]byte(signature))
}

func splitCallID(id string) (string, string) {
	if key, data, ok := strings.Cut(id, ".sig."); ok {
		if sig, err := base64.RawURLEncoding.DecodeString(data); err == nil {
			return key, string(sig)
		}
	}
	return id, ""
}

func toolArguments(c ToolCall) (json.RawMessage, error) {
	args := strings.TrimSpace(c.Function.Arguments)
	if args == "" {
		args = "{}"
	}
	if args[0] != '{' || !json.Valid([]byte(args)) {
		return nil, errors.New("function arguments must be a JSON object")
	}
	return json.RawMessage(args), nil
}
