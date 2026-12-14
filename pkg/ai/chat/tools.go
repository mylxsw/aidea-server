package chat

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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
	extra := m.Name + nativeID(m.ToolCallID) + m.ReasoningContent
	if len(m.ToolCalls) > 0 {
		calls := slices.Clone(m.ToolCalls)
		for i := range calls {
			calls[i].ID = nativeID(calls[i].ID)
			calls[i].Index = nil
		}
		data, _ := json.Marshal(calls)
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

// Legacy wire format. New responses use short replay references.
func splitCallID(id string) (string, string) {
	if key, data, ok := strings.Cut(id, ".sig."); ok {
		if sig, err := base64.RawURLEncoding.DecodeString(data); err == nil {
			return key, string(sig)
		}
	}
	return nativeID(id), ""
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

var ErrInvalidRequest = errors.New("invalid chat request")

func invalidRequest(message string) error { return fmt.Errorf("%w: %s", ErrInvalidRequest, message) }

// Preserve the distinction between an omitted stream flag and explicit false.
func (req *Request) UnmarshalJSON(data []byte) error {
	type plain Request
	var v struct {
		plain
		Stream *bool `json:"stream"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*req = Request(v.plain)
	req.StreamSpecified = v.Stream != nil
	req.Stream = v.Stream != nil && *v.Stream
	return nil
}

func (req Request) UserTurn() bool {
	return len(req.Messages) > 0 && req.Messages[len(req.Messages)-1].Role == "user"
}

func (m Message) textContent() string {
	if m.Role != "tool" || len(m.MultipartContents) == 0 {
		return m.Content
	}
	var text strings.Builder
	for _, part := range m.MultipartContents {
		if part != nil {
			text.WriteString(part.Text)
		}
	}
	return text.String()
}

// This SDK rejects tools on the o1 series before making an HTTP request.
func checkModelTools(model string, tools bool) error {
	if tools && strings.HasPrefix(strings.TrimPrefix(model, "openai:"), "o1") {
		return invalidRequest("o1 models do not support tool calls on this channel")
	}
	return nil
}

// One contiguous run of results must consume every outstanding ID exactly
// once. Parallel results may arrive in any order.
func (req Request) ValidateTools() error {
	if err := checkModelTools(req.Model, len(req.Tools) > 0 || req.ToolChoice != nil || req.Messages.hasTools()); err != nil {
		return err
	}
	pending, seen := map[string]bool{}, map[string]bool{}
	total := 0
	for _, m := range req.Messages {
		if m.Role == "tool" {
			if len(m.ToolCalls) > 0 || !pending[m.ToolCallID] {
				return invalidRequest("unknown or duplicate tool_call_id")
			}
			delete(pending, m.ToolCallID)
			for _, p := range m.MultipartContents {
				if p == nil || p.Type != "text" || p.ImageURL != nil || p.FileURL != nil {
					return invalidRequest("tool content must contain only text parts")
				}
			}
			continue
		}
		if len(pending) > 0 {
			return invalidRequest("missing tool result")
		}
		if m.ToolCallID != "" || (len(m.ToolCalls) > 0 && m.Role != "assistant") {
			return invalidRequest("invalid tool message role")
		}
		for _, c := range m.ToolCalls {
			id := nativeID(c.ID)
			if strings.TrimSpace(id) == "" || seen[id] {
				return invalidRequest("missing or duplicate tool call ID")
			}
			if len(id) > 512 {
				return invalidRequest("tool call ID too long")
			}
			if _, value, ok := strings.Cut(c.ID, replayMarker); ok && (len(value) != 36 || strings.Contains(c.ID, ".sig.")) {
				return invalidRequest("invalid tool replay reference")
			}
			if _, value, ok := strings.Cut(c.ID, ".sig."); ok {
				total += len(value)
				if len(value) > base64.RawURLEncoding.EncodedLen(maxReplaySize) || total > maxReplayPerRequest {
					return invalidRequest("tool signature too large")
				}
				if _, sig := splitCallID(c.ID); sig == "" {
					return invalidRequest("invalid legacy tool signature")
				}
			}
			pending[c.ID], seen[id] = true, true
		}
	}
	if len(pending) > 0 {
		return invalidRequest("missing tool result")
	}
	return nil
}
