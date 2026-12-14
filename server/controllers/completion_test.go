package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mylxsw/aidea-server/pkg/ai/chat"
	"github.com/mylxsw/aidea-server/pkg/ai/openai"
	"github.com/mylxsw/aidea-server/pkg/ai/streamwriter"
	"github.com/mylxsw/aidea-server/pkg/repo"
	"github.com/mylxsw/aidea-server/server/auth"
	"github.com/stretchr/testify/require"
)

func agentWriter(t *testing.T, body string) (*streamwriter.StreamWriter, *chat.Request, *httptest.ResponseRecorder) {
	t.Helper()
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	sw, req, err := streamwriter.New[chat.Request](false, false, r, rec)
	require.NoError(t, err)
	(&OpenAIController{}).configureCompletion(req, sw, "")
	require.True(t, req.OpenAIProtocol)
	return sw, req, rec
}

func TestAgentRoundTrip(t *testing.T) {
	requests := make(chan chat.Request, 3)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chat.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		requests <- req
		if !req.Stream {
			fmt.Fprint(w, `{"choices":[{"message":{"content":null,"reasoning":"plan","tool_calls":[{"id":"c","type":"function","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":4,"completion_tokens":3,"total_tokens":7}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if len(req.Messages) > 1 {
			fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"OK"},"finish_reason":"stop"}]}

data: [DONE]

`)
			return
		}
		fmt.Fprint(w, `data: {"choices":[{"delta":{"reasoning_content":"plan"}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c","type":"function","function":{"name":"lookup","arguments":"{"}},{"index":1,"id":"d","type":"function","function":{"name":"lookup","arguments":"{"}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"}"}},{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}

data: {"choices":[],"usage":{"prompt_tokens":8,"completion_tokens":5,"total_tokens":13}}

data: [DONE]

`)
	}))
	defer upstream.Close()
	ctl := OpenAIController{chat: chat.NewOpenAIChat(openai.NewOpenAIClient(&openai.Config{OpenAIServers: []string{upstream.URL}, OpenAIKeys: []string{"test"}}, nil))}
	const first = `{"model":"m","stream":true,"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"go"}]}`
	sw, req, w := agentWriter(t, first)
	reply, thinking, err, done := ctl.chatWithRetry(context.Background(), req, &auth.UserOptional{User: &auth.User{}}, nil, sw, nil, 0, time.Now(), 0, 1)
	sw.Close()
	require.NoError(t, err)
	require.False(t, done)
	require.Empty(t, reply.Text)
	require.Equal(t, "plan", thinking.Content)
	require.Len(t, reply.ToolCalls, 2)
	require.Len(t, requests, 1)
	require.Len(t, (<-requests).Tools, 1)
	require.Equal(t, "text/event-stream", w.Header().Get("Content-Type"))
	var chunks []completion
	events := strings.Split(strings.TrimSpace(w.Body.String()), "\n\n")
	require.Equal(t, "data: [DONE]", events[len(events)-1])
	for _, line := range events[:len(events)-1] {
		var chunk completion
		require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &chunk))
		require.Equal(t, "chat.completion.chunk", chunk.Object)
		require.NotEmpty(t, chunk.ID)
		if len(chunks) > 0 {
			require.Equal(t, chunks[0].ID, chunk.ID)
		}
		chunks = append(chunks, chunk)
	}
	require.Len(t, chunks, 5)
	require.Equal(t, "plan", chunks[0].Choices[0].Delta.Reasoning)
	require.Nil(t, chunks[0].Choices[0].FinishReason)
	require.Equal(t, "assistant", chunks[0].Choices[0].Delta.Role)
	require.Equal(t, "tool_calls", *chunks[3].Choices[0].FinishReason)
	require.Empty(t, chunks[4].Choices)
	require.Equal(t, 13, chunks[4].Usage.TotalTokens)
	// Reassemble the two interleaved calls exactly as a client does.
	calls := chunks[1].Choices[0].Delta.Calls
	for _, d := range chunks[2].Choices[0].Delta.Calls {
		calls[*d.Index].Function.Arguments += d.Function.Arguments
	}
	for i := range calls {
		calls[i].Index = nil
		require.Equal(t, "{}", calls[i].Function.Arguments)
	}
	require.Equal(t, reply.ToolCalls, calls)
	model := &repo.Model{Meta: repo.ModelMeta{OutputPrice: 100}}
	paid := ctl.resolveConsumeQuota(req, chat.Response{ToolCalls: calls}, false, model)
	require.Positive(t, paid.TotalPrice)
	require.Greater(t, paid.OutputTokens, ctl.resolveConsumeQuota(req, chat.Response{}, false, model).OutputTokens)
	require.Zero(t, ctl.resolveConsumeQuota(req, chat.Response{}, false, model).TotalPrice)
	require.Zero(t, ctl.resolveConsumeQuota(req, chat.Response{ToolCalls: calls}, true, model).TotalPrice)

	req.Messages = append(req.Messages, chat.Message{Role: "assistant", ToolCalls: calls, ReasoningContent: thinking.Content},
		chat.Message{Role: "tool", ToolCallID: "c", Content: "one"}, chat.Message{Role: "tool", ToolCallID: "d", Content: "two"})
	req.StreamOptions = &chat.StreamOptions{IncludeUsage: true}
	data, err := json.Marshal(req)
	require.NoError(t, err)
	sw, req, w = agentWriter(t, string(data))
	final, err := forwardCompletion(context.Background(), ctl.chat, req, sw)
	sw.Close()
	require.NoError(t, err)
	require.Equal(t, req.Messages, (<-requests).Messages)
	require.Equal(t, "OK", final.Text)
	require.Contains(t, w.Body.String(), `"content":"OK"`)
	require.Contains(t, w.Body.String(), `"finish_reason":"stop"`)
	require.Contains(t, w.Body.String(), `"choices":[],"usage":{`)

	sw, req, w = agentWriter(t, strings.Replace(first, `"stream":true`, `"stream":false`, 1))
	_, err = forwardCompletion(context.Background(), ctl.chat, req, sw)
	sw.Close()
	require.NoError(t, err)
	var answer completion
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &answer))
	require.Equal(t, "chat.completion", answer.Object)
	require.Equal(t, "plan", answer.Choices[0].Message.ReasoningContent)
	require.Equal(t, "c", answer.Choices[0].Message.ToolCalls[0].ID)
	require.Equal(t, "tool_calls", *answer.Choices[0].FinishReason)
	require.Equal(t, 7, answer.Usage.TotalTokens)
	require.False(t, (<-requests).Stream)
	require.Contains(t, w.Header().Get("Content-Type"), "application/json")
}

type agentStub struct {
	*chat.OpenAIChat
	calls  int
	chunks []chat.Response
}

func (c *agentStub) ChatStream(ctx context.Context, req chat.Request) (<-chan chat.Response, error) {
	c.calls++
	out := make(chan chat.Response, len(c.chunks))
	for _, chunk := range c.chunks {
		out <- chunk
	}
	close(out)
	return out, nil
}

func TestAgentStreamFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		chunks   []chat.Response
		attempts int
	}{
		{"empty", nil, 2},
		{"partial", []chat.Response{{ToolCalls: []chat.ToolCall{{ID: "c"}}}, {ErrorCode: "stream_error"}}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &agentStub{chunks: tc.chunks}
			ctl := OpenAIController{chat: stub}
			sw, req, w := agentWriter(t, `{"model":"m","stream":true,"reasoning_effort":"high","messages":[{"role":"user","content":"go"}]}`)
			_, _, _, done := ctl.chatWithRetry(context.Background(), req, &auth.UserOptional{User: &auth.User{}}, nil, sw, nil, 0, time.Now(), 0, 1)
			sw.Close()
			require.True(t, done)
			require.Equal(t, tc.attempts, stub.calls)
			require.Contains(t, w.Body.String(), `"error"`)
			require.NotContains(t, w.Body.String(), `"finish_reason":"tool_calls"`)
		})
	}
}

func TestAgentProtocolSelection(t *testing.T) {
	for _, tc := range []struct {
		name     string
		api      bool
		protocol string
		standard bool
	}{
		{"legacy", false, "", false},
		{"application", false, "openai", true},
		{"api", true, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","flags":["reasoning"],"messages":[{"role":"user","content":"hello"}]}`))
			sw, req, err := streamwriter.New[chat.Request](false, false, r, w)
			require.NoError(t, err)
			ctl := OpenAIController{apiMode: tc.api}
			ctl.configureCompletion(req, sw, tc.protocol)
			require.Equal(t, tc.standard, req.OpenAIProtocol)
			require.NoError(t, sw.WriteErrorStream(chat.ErrContentFilter, http.StatusBadRequest))
			sw.Close()
			if tc.standard {
				require.Equal(t, http.StatusBadRequest, w.Code)
				require.True(t, json.Valid(w.Body.Bytes()))
			} else {
				require.Contains(t, w.Body.String(), "data: [DONE]")
			}
		})
	}
}

func TestAgentCompletionFallback(t *testing.T) {
	require.Equal(t, "tool_calls", finishReason(chat.Response{ToolCalls: []chat.ToolCall{{ID: "c"}}}))
	require.Equal(t, "stop", finishReason(chat.Response{Text: "ok"}))
	negative := -1
	require.Error(t, mergeToolDelta(&chat.Response{}, map[int]*toolFragments{}, []chat.ToolCall{{Index: &negative}}))
	sw, req, _ := agentWriter(t, `{"stream":true,"reasoning_effort":"off"}`)
	defer sw.Close()
	stub := &agentStub{chunks: []chat.Response{{Text: "answer", InputTokens: 10}, {OutputTokens: 3, FinishReason: "stop"}}}
	result, err := forwardCompletion(context.Background(), stub, req, sw)
	require.NoError(t, err)
	require.Equal(t, 13, completionUsage(req, result).TotalTokens)
}
