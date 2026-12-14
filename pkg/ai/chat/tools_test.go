package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/mylxsw/aidea-server/pkg/ai/anthropic"
	"github.com/mylxsw/aidea-server/pkg/ai/dashscope"
	"github.com/mylxsw/aidea-server/pkg/ai/deepseek"
	"github.com/mylxsw/aidea-server/pkg/ai/google"
	"github.com/mylxsw/aidea-server/pkg/ai/moonshot"
	"github.com/mylxsw/aidea-server/pkg/ai/oneapi"
	oai "github.com/mylxsw/aidea-server/pkg/ai/openai"
	"github.com/mylxsw/aidea-server/pkg/ai/openrouter"
	"github.com/mylxsw/aidea-server/pkg/ai/zhipuai"
	"github.com/stretchr/testify/require"
)

func agentRequest(t *testing.T) Request {
	t.Helper()
	var req Request
	require.NoError(t, json.Unmarshal([]byte(`{
        "model":"test","parallel_tool_calls":false,"reasoning_effort":"low",
        "tool_choice":"auto","tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],
        "messages":[{"role":"user","content":"start"},
        {"role":"assistant","content":null,"reasoning_content":"thinking","tool_calls":[{"id":"x","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
        {"role":"tool","tool_call_id":"x","content":"result"}]}`), &req))
	return req.Init()
}

func TestAgentContext(t *testing.T) {
	req := agentRequest(t)
	req.Messages[2].Content = ""
	req.Messages[1].ToolCalls = append(req.Messages[1].ToolCalls, ToolCall{ID: "y"})
	req.Messages = append(req.Messages, Message{Role: "tool", ToolCallID: "y", Content: "private"})
	req.Messages[1].ToolCalls[0].Function.Arguments = `{"password":"private"}`
	require.Equal(t, req.Messages, req.Init().Messages.Fix().Purification())
	logData, _ := json.Marshal(req.Messages.ToLogEntry())
	require.NotContains(t, string(logData), "private")
	require.NotContains(t, string(logData), "thinking")
	copy := req.Clone()
	copy.Messages[1].ToolCalls[0].ID = "changed"
	copy.Tools[0].Function.Parameters.(map[string]any)["type"] = "changed"
	*copy.ParallelToolCalls = true
	require.Equal(t, "x", req.Messages[1].ToolCalls[0].ID)
	require.Equal(t, "object", req.Tools[0].Function.Parameters.(map[string]any)["type"])
	require.False(t, *req.ParallelToolCalls)
	active := req.Messages
	n, err := req.InputTokenCount()
	require.NoError(t, err)
	plain, err := MessageTokenCount(Messages{{Role: "user", Content: "start"}}, req.Model)
	require.NoError(t, err)
	require.Greater(t, n, plain)
	req.Messages = append(Messages{{Role: "system", Content: "keep"}, {Role: "user", Content: "old"}, {Role: "assistant", Content: "answer"}}, active...)
	for _, window := range []int64{0, 5} {
		fixed, count, err := req.FixContextWindow(ChatTestClient{}, window, n, 2000)
		require.NoError(t, err)
		require.Equal(t, int64(n), count)
		require.Equal(t, active, fixed.Messages[1:])
	}
	_, _, err = req.FixContextWindow(ChatTestClient{}, 1, n-1, 2000)
	require.Error(t, err)
	_, _, err = req.FixContextWindow(ChatTestClient{}, 1, n, 15)
	require.Error(t, err)
	_, _, err = ReduceMessageContext(active[2:], req.Model, 2000)
	require.Error(t, err)
}

func TestAgentLegacy(t *testing.T) {
	for _, body := range []string{
		`{"content":"","multipart_content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]}`,
		`{"content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]}`,
	} {
		var msg Message
		require.NoError(t, json.Unmarshal([]byte(body), &msg))
		msg.Role = "user"
		req := Request{Flags: []string{"reasoning"}, Messages: Messages{msg}}.Init()
		require.True(t, req.EnableReasoning())
		require.False(t, req.AgentRequest())
		require.True(t, req.Messages.HasImage())
		wire, err := json.Marshal(completionRequest(req))
		require.NoError(t, err)
		require.Contains(t, string(wire), "image_url")
		for _, key := range []string{"tools", "reasoning_effort", "parallel_tool_calls", "stream_options"} {
			require.NotContains(t, string(wire), key)
		}
	}
	req := Request{Flags: []string{"reasoning"}, Messages: Messages{{Role: "user", Content: "hello"}}}
	a, err := NewAnthropicChat(nil).initRequest(req)
	require.NoError(t, err)
	require.Equal(t, 16000, a.Thinking.BudgetTokens)
	require.Equal(t, "hello", a.Messages[0].Content[0].Text)
	for level, budget := range map[string]int{"off": 0, "none": 0, "minimal": 1024, "low": 2048, "medium": 8192, "high": 16000} {
		req.ReasoningEffort = level
		require.Equal(t, budget > 0, req.EnableReasoning())
		require.Equal(t, budget, req.thinkingBudget())
	}
}

type mockTransport struct {
	base     *url.URL
	original http.RoundTripper
}

func (m mockTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.URL.Scheme, r.URL.Host = m.base.Scheme, m.base.Host
	return m.original.RoundTrip(r)
}

func TestAgentCompatible(t *testing.T) {
	requests := make(chan []byte, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		requests <- b
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") || r.Header.Get("Authorization") == "" {
			t.Errorf("bad endpoint or authorization")
		}
		if strings.Contains(string(b), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"choices":[{"delta":{"reasoning":"plan","tool_calls":[{"index":0,"type":"function","id":"y","function":{"name":"lookup","arguments":"{"}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}

data: {"choices":[],"usage":{"prompt_tokens":4,"completion_tokens":7,"total_tokens":11}}

data: [DONE]

`)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":null,"reasoning_content":"plan","tool_calls":[{"type":"function","id":"y","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"total_tokens":11}}`)
	}))
	defer server.Close()
	// Direct the two fixed vendor endpoints to the local test server as well.
	base, err := url.Parse(server.URL)
	require.NoError(t, err)
	original := http.DefaultTransport
	http.DefaultTransport = mockTransport{base, original}
	defer func() { http.DefaultTransport = original }()
	client := oai.NewOpenAIClient(&oai.Config{OpenAIServers: []string{server.URL}, OpenAIKeys: []string{"test"}}, nil)
	for name, adapter := range map[string]Chat{
		"OpenAI": NewOpenAIChat(client), "OneAPI": NewOneAPIChat(oneapi.New(client, nil)),
		"DeepSeek": NewDeepSeekChat(deepseek.NewDeepSeek(client)), "OpenRouter": NewOpenRouterChat(openrouter.NewOpenRouter(client)),
		"Moonshot": NewMoonshotChat(moonshot.New(client)), "DashScope": NewDashScopeChat(dashscope.New("test"), nil),
		"Zhipu": NewZhipuChat(zhipuai.NewZhipuAI("test.key")),
	} {
		t.Run(name, func(t *testing.T) {
			req := agentRequest(t)
			req.Messages[2].Content = ""
			req.ToolChoice = map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}
			req.StreamOptions = &StreamOptions{IncludeUsage: true}
			result, err := adapter.Chat(context.Background(), req)
			require.NoError(t, err)
			require.Equal(t, "plan", result.ReasoningContent)
			require.Empty(t, result.Text)
			require.Equal(t, "tool_calls", result.FinishReason)
			require.Equal(t, "{}", result.ToolCalls[0].Function.Arguments)
			require.Equal(t, 11, result.Usage.TotalTokens)
			stream, err := adapter.ChatStream(context.Background(), req)
			require.NoError(t, err)
			var chunks []Response
			for r := range stream {
				chunks = append(chunks, r)
			}
			require.Len(t, chunks, 3)
			require.Equal(t, "plan", chunks[0].ReasoningContent)
			require.Equal(t, "y", chunks[0].ToolCalls[0].ID)
			require.Equal(t, 0, *chunks[1].ToolCalls[0].Index)
			require.Equal(t, "tool_calls", chunks[1].FinishReason)
			require.Equal(t, 11, chunks[2].Usage.TotalTokens)
			for _, streaming := range []bool{false, true} {
				wire := <-requests
				require.Contains(t, string(wire), `"content":""`)
				var got Request
				require.NoError(t, json.Unmarshal(wire, &got))
				require.Equal(t, req.Messages, got.Messages)
				require.Equal(t, req.Tools, got.Tools)
				require.Equal(t, req.ToolChoice, got.ToolChoice)
				require.Equal(t, req.ParallelToolCalls, got.ParallelToolCalls)
				require.Equal(t, req.ReasoningEffort, got.ReasoningEffort)
				require.Equal(t, streaming, got.StreamOptions != nil)
			}
		})
	}
}

func TestAgentAnthropic(t *testing.T) {
	requests := make(chan anthropic.MessageRequest, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q anthropic.MessageRequest
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
		}
		requests <- q
		if r.URL.Path != "/v1/messages" {
			t.Error(r.URL.Path)
		}
		if !q.Stream {
			fmt.Fprint(w, `{"content":[{"type":"thinking","thinking":"plan","signature":"sig"},{"type":"tool_use","id":"y","name":"lookup","input":{"x":1}}],"stop_reason":"tool_use","usage":{"input_tokens":3,"output_tokens":5}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"type":"message_start","message":{"usage":{"input_tokens":3}}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan"}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}

data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"y","name":"lookup","input":{}}}

data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{"}}

data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"}"}}

data: {"type":"content_block_stop","index":1}

data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}

data: {"type":"message_stop"}

`)
	}))
	defer server.Close()
	adapter := NewAnthropicChat(anthropic.New(server.URL, "test", server.Client()))
	req := agentRequest(t)
	response, err := adapter.Chat(context.Background(), req)
	require.NoError(t, err)
	q := <-requests
	require.Equal(t, "lookup", q.Tools[0].Name)
	require.True(t, q.ToolChoice.DisableParallel)
	require.Equal(t, 2048, q.Thinking.BudgetTokens)
	require.Equal(t, "tool_use", q.Messages[1].Content[0].Type)
	require.Equal(t, "x", q.Messages[2].Content[0].ToolUseID)
	require.Equal(t, "result", *q.Messages[2].Content[0].Content)
	require.Equal(t, "plan", response.ReasoningContent)
	require.Equal(t, "tool_calls", response.FinishReason)
	require.Equal(t, `{"x":1}`, response.ToolCalls[0].Function.Arguments)
	req.Messages = append(req.Messages, Message{Role: "assistant", ToolCalls: response.ToolCalls, ReasoningContent: response.ReasoningContent}, Message{Role: "tool", ToolCallID: response.ToolCalls[0].ID})
	stream, err := adapter.ChatStream(context.Background(), req)
	require.NoError(t, err)
	q = <-requests
	require.Equal(t, "sig", q.Messages[3].Content[0].Signature)
	require.Equal(t, "y", q.Messages[4].Content[0].ToolUseID)
	var args, reason, finish string
	var tokens int
	for r := range stream {
		reason += r.ReasoningContent
		tokens += r.InputTokens + r.OutputTokens
		finish += r.FinishReason
		for _, c := range r.ToolCalls {
			require.Equal(t, 0, *c.Index)
			args += c.Function.Arguments
		}
	}
	require.Equal(t, "{}", args)
	require.Equal(t, "plan", reason)
	require.Equal(t, "tool_calls", finish)
	require.Equal(t, 8, tokens)
	req.ToolChoice = "required"
	forced, err := adapter.initRequest(req)
	require.NoError(t, err)
	require.Equal(t, "any", forced.ToolChoice.Type)
	require.Nil(t, forced.Thinking)
}

func TestAgentGemini(t *testing.T) {
	requests := make(chan google.Request, 3)
	const response = `{"candidates":[{"content":{"parts":[{"thought":true,"text":"plan"},{"functionCall":{"name":"lookup","args":{"x":1}},"thoughtSignature":"sig"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":4,"thoughtsTokenCount":1,"totalTokenCount":8}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q google.Request
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
		}
		requests <- q
		if strings.HasSuffix(r.URL.Path, ":generateContent") {
			fmt.Fprint(w, response)
		} else if q.GenerationConfig.ThinkingConfig.Budget > 0 {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", response)
		} else {
			fmt.Fprintf(w, "[%s]", response)
		}
	}))
	defer server.Close()
	adapter := NewGoogleChat(google.NewGoogleAI(server.URL, "test"))
	req := agentRequest(t)
	req.ToolChoice = map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}
	r, err := adapter.Chat(context.Background(), req)
	require.NoError(t, err)
	q := <-requests
	require.Equal(t, "lookup", q.Tools[0].FunctionDeclarations[0].Name)
	require.Equal(t, "ANY", q.ToolConfig.Calling.Mode)
	require.Equal(t, []string{"lookup"}, q.ToolConfig.Calling.Allowed)
	require.Equal(t, 2048, q.GenerationConfig.ThinkingConfig.Budget)
	require.Equal(t, "lookup", q.Contents[1].Parts[0].FunctionCall.Name)
	require.Equal(t, "lookup", q.Contents[2].Parts[0].FunctionResponse.Name)
	require.JSONEq(t, `{"result":"result"}`, string(q.Contents[2].Parts[0].FunctionResponse.Response))
	require.Equal(t, "plan", r.ReasoningContent)
	require.Equal(t, "tool_calls", r.FinishReason)
	require.Equal(t, 5, r.OutputTokens)
	require.NotEmpty(t, r.ToolCalls[0].ID)
	require.Nil(t, r.ToolCalls[0].Index)
	req.Messages = append(req.Messages, Message{Role: "assistant", ToolCalls: r.ToolCalls}, Message{Role: "tool", ToolCallID: r.ToolCalls[0].ID, Content: "{}"})
	for _, effort := range []string{"low", "off"} {
		req.ReasoningEffort = effort
		stream, err := adapter.ChatStream(context.Background(), req)
		require.NoError(t, err)
		q = <-requests
		require.Equal(t, "sig", q.Contents[3].Parts[0].Signature)
		require.Empty(t, q.Contents[3].Parts[0].FunctionCall.ID)
		chunk := <-stream
		require.Equal(t, "plan", chunk.ReasoningContent)
		require.Equal(t, 0, *chunk.ToolCalls[0].Index)
		require.Equal(t, `{"x":1}`, chunk.ToolCalls[0].Function.Arguments)
		require.Equal(t, 8, chunk.Usage.TotalTokens)
		_, ok := <-stream
		require.False(t, ok)
	}
}

func TestAgentInvalidInputs(t *testing.T) {
	for _, body := range []string{`{"content":123}`, `{"content":[null]}`, `{"content":[{"type":"image_url"}]}`, `{"content":[42]}`, `{"role":[]}`} {
		var msg Message
		require.Error(t, json.Unmarshal([]byte(body), &msg))
	}
	req := agentRequest(t)
	for _, adapter := range []Chat{NewZhipuChat(zhipuai.NewZhipuAI("")), NewDashScopeChat(dashscope.New(), nil)} {
		_, err := adapter.Chat(context.Background(), req)
		require.Error(t, err)
		_, err = adapter.ChatStream(context.Background(), req)
		require.Error(t, err)
	}
	a, g := NewAnthropicChat(nil), NewGoogleChat(nil)
	req.Messages[1].ToolCalls[0].Function.Arguments = "invalid"
	_, err := a.initRequest(req)
	require.Error(t, err)
	_, err = g.initRequest(req)
	require.Error(t, err)
	req.Tools[0].Function = nil
	req.Messages = req.Messages[:1]
	_, err = a.initRequest(req)
	require.Error(t, err)
	_, err = g.initRequest(req)
	require.Error(t, err)
	req.Tools = nil
	req.Messages = append(req.Messages, Message{Role: "tool", ToolCallID: "unknown"})
	_, err = g.initRequest(req)
	require.Error(t, err)
}

func TestAgentNativeParallelResults(t *testing.T) {
	req := agentRequest(t)
	req.Messages[1].ToolCalls[0].Function.Arguments = ""
	second := req.Messages[1].ToolCalls[0]
	second.ID = "y"
	req.Messages[1].ToolCalls = append(req.Messages[1].ToolCalls, second)
	req.Messages = append(req.Messages, Message{Role: "tool", ToolCallID: "y", Content: "{}"})
	req.Messages = append(Messages{{Role: "system", Content: "system"}}, req.Messages...)
	req.ToolChoice = map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}
	req.Tools[0].Function.Parameters = nil
	a, err := NewAnthropicChat(nil).initRequest(req)
	require.NoError(t, err)
	require.Equal(t, "tool", a.ToolChoice.Type)
	require.Equal(t, "lookup", a.ToolChoice.Name)
	require.Len(t, a.Messages[2].Content, 2)
	require.Equal(t, "y", a.Messages[2].Content[1].ToolUseID)
	g, err := NewGoogleChat(nil).initRequest(req)
	require.NoError(t, err)
	require.Equal(t, "system", g.SystemInstruction.Parts[0].Text)
	require.Len(t, g.Contents[2].Parts, 2)
	require.Equal(t, "y", g.Contents[2].Parts[1].FunctionResponse.ID)
	require.Equal(t, "stop", anthropicFinish("end_turn"))
	require.Equal(t, "length", anthropicFinish("max_tokens"))
	for reason, want := range map[string]string{"STOP": "stop", "MAX_TOKENS": "length", "SAFETY": "content_filter"} {
		part := req.geminiResponse(context.Background(), google.Response{Candidates: []google.Candidate{{FinishReason: reason, Content: google.Message{Parts: []google.MessagePart{{Text: "answer"}}}}}}, nil)
		require.Equal(t, want, part.FinishReason)
		require.Equal(t, "answer", part.Text)
	}
}

func TestAgentCloneMultipart(t *testing.T) {
	req := agentRequest(t)
	req.Tools[0].Function.Parameters = map[string]any{"required": []any{"x"}}
	req.Messages[0].MultipartContents = []*MultipartContent{{Type: "image_url", ImageURL: &ImageURL{URL: "img"}}}
	clone := req.Clone()
	clone.Messages[0].MultipartContents[0].ImageURL.URL = "new"
	clone.Tools[0].Function.Parameters.(map[string]any)["required"].([]any)[0] = "changed"
	require.Equal(t, "img", req.Messages[0].MultipartContents[0].ImageURL.URL)
	require.Equal(t, "x", req.Tools[0].Function.Parameters.(map[string]any)["required"].([]any)[0])
	req.Model = "o3-mini"
	req.MaxTokens = 42
	wire := completionRequest(req)
	require.Zero(t, wire.MaxTokens)
	require.Equal(t, 42, wire.MaxCompletionTokens)
}

func TestAgentGeminiReverseResults(t *testing.T) {
	req := agentRequest(t)
	parts := []google.MessagePart{
		{FunctionCall: &google.FunctionCall{Name: "lookup", Args: json.RawMessage(`{"key":"A"}`)}},
		{FunctionCall: &google.FunctionCall{Name: "lookup", Args: json.RawMessage(`{"key":"B"}`)}},
	}
	response := req.geminiResponse(context.Background(), google.Response{Candidates: []google.Candidate{{Content: google.Message{Parts: parts}}}}, nil)
	calls := response.ToolCalls
	require.Len(t, calls, 2)
	require.NotEqual(t, calls[0].ID, calls[1].ID)
	req.Messages = Messages{req.Messages[0], {Role: "assistant", ToolCalls: calls},
		{Role: "tool", ToolCallID: calls[1].ID, Content: "B"},
		{Role: "tool", ToolCallID: calls[0].ID, Content: "A"}}
	native, err := NewGoogleChat(nil).initRequest(req)
	require.NoError(t, err)
	results := native.Contents[2].Parts
	require.Len(t, results, 2)
	for i, key := range []string{"A", "B"} {
		r := results[i].FunctionResponse
		require.Empty(t, r.ID)
		require.Equal(t, "lookup", r.Name)
		require.JSONEq(t, fmt.Sprintf(`{"result":"%s"}`, key), string(r.Response))
	}
}
