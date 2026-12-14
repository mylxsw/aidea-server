package controllers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mylxsw/aidea-server/config"
	"github.com/mylxsw/aidea-server/pkg/ai/anthropic"
	"github.com/mylxsw/aidea-server/pkg/ai/chat"
	"github.com/mylxsw/aidea-server/pkg/ai/openai"
	"github.com/mylxsw/aidea-server/pkg/ai/streamwriter"
	"github.com/mylxsw/aidea-server/pkg/repo"
	"github.com/mylxsw/aidea-server/server/auth"
	"github.com/stretchr/testify/require"
)

func TestAgentUpstreamTermination(t *testing.T) {
	const call = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c","type":"function","function":{"name":"lookup"%s}}]}}]}` + "\n\n"
	const stop = `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n"
	const done = "data: [DONE]\n\n"
	complete := fmt.Sprintf(call, `,"arguments":"{}"`)
	partial := fmt.Sprintf(call, `,"arguments":"{"`)
	const finish = `{"index":0,"delta":{},"finish_reason":"tool_calls"}`
	const second = `{"index":1,"id":"late","type":"function","function":{"name":"lookup","arguments":"{}"}}`
	const late = `{"index":0,"delta":{"tool_calls":[` + second + `]}}`
	const parallel = `{"index":0,"delta":{"tool_calls":[{"index":0,"id":"x","type":"function","function":{"name":"lookup","arguments":"{}"}},` + second + `]}}`
	frame := func(choices ...string) string {
		return `data: {"choices":[` + strings.Join(choices, ",") + `]}` + "\n\n"
	}
	for _, tc := range []struct {
		name, body string
		ok         bool
	}{
		{"initial error after id", `data: {"id":"same","error":{"message":"stream failed","code":502}}` + "\n\n" + done, false},
		{"initial bad then valid finish", strings.Replace(stop, "tool_calls", "error", 1) + stop + done, false},
		{"initial finish then tool", stop + complete + done, false},
		{"initial duplicate finish", stop + stop + done, false},
		{"initial role then EOF", frame(`{"index":0,"delta":{"role":"assistant"}}`), false},
		{"initial finish without calls", stop + done, false},
		{"same frame finish then tool", complete + frame(finish, late) + done, false},
		{"same frame duplicate finish", complete + frame(finish, finish) + done, false},
		{"same frame different candidates", frame(`{"index":0,"delta":{"content":"discard-me"}}`, strings.Replace(late, `"index":0`, `"index":1`, 1)) + done, false},
		{"unexpected candidate", complete + frame(strings.Replace(late, `"index":0`, `"index":1`, 1)) + stop + done, false},
		{"parallel calls", frame(parallel) + stop + done, true},
		{"id only", fmt.Sprintf(call, ""), false},
		{"unfinished object", partial, false},
		{"invalid despite finish", partial + stop + done, false},
		{"complete but bare EOF", complete, false},
		{"invalid reason", complete + strings.Replace(stop, "tool_calls", "unknown", 1), false},
		{"reasoning only", `data: {"choices":[{"delta":{"reasoning_content":"plan"},"finish_reason":"stop"}]}` + "\n\n" + done, false},
		{"finish then bare EOF", complete + stop, false},
		{"error first", complete + `data: {"error":{"message":"stream failed","code":502}}` + "\n\n" + done, false},
		{"error after id", complete + `data: {"id":"same","error":{"message":"stream failed","code":502}}` + "\n\n" + done, false},
		{"invalid then valid finish", complete + strings.Replace(stop, "tool_calls", "error", 1) + stop + done, false},
		{"delta after finish", complete + stop + complete, false},
		{"delta after finish with done", complete + stop + complete + done, false},
		{"duplicate finish", complete + stop + stop + done, false},
		{"zero completion", complete + stop + `data: {"choices":[],"usage":{"completion_tokens":0,"total_tokens":987}}

` + done, true},
		{"zero usage", complete + stop + `data: {"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0}}

` + done, true},
		{"stale total", complete + stop + `data: {"choices":[],"usage":{"prompt_tokens":987,"total_tokens":987}}

data: {"choices":[],"usage":{"completion_tokens":43}}

` + done, true},
		{"split usage", complete + stop + `data: {"choices":[],"usage":{"prompt_tokens":987}}

data: {"choices":[],"usage":{"completion_tokens":43}}

` + done, true},
		{"normal terminal", complete + done, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				// A retry would mask the first failure with a successful tool turn.
				if attempts.Add(1) > 1 {
					fmt.Fprint(w, complete+stop+done)
					return
				}
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			ctl := OpenAIController{chat: chat.NewOpenAIChat(openai.NewOpenAIClient(&openai.Config{OpenAIServers: []string{srv.URL}, OpenAIKeys: []string{"test"}}, nil))}
			sw, req, w := agentWriter(t, `{"model":"m","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"go"}]}`)
			result, _, _, abort := ctl.chatWithRetry(context.Background(), req, &auth.UserOptional{User: &auth.User{}}, nil, sw, nil, 0, time.Now(), 0, 1)
			sw.Close()
			require.EqualValues(t, 1, attempts.Load())
			require.Equal(t, !tc.ok, abort)
			body := w.Body.String()
			for _, marker := range []string{`"finish_reason":"tool_calls"`, `"usage":`, "[DONE]"} {
				require.Equal(t, tc.ok, strings.Contains(body, marker), body)
			}
			if tc.name == "zero completion" {
				require.Contains(t, body, `"prompt_tokens":987`)
				require.Contains(t, body, `"completion_tokens":0`)
			}
			if tc.name == "zero usage" {
				require.Contains(t, body, `"prompt_tokens":0`)
				require.Contains(t, body, `"completion_tokens":0`)
			}
			if tc.name == "parallel calls" {
				require.Len(t, result.ToolCalls, 2)
				require.Equal(t, "late", result.ToolCalls[1].ID)
			}
			if tc.name == "split usage" || tc.name == "stale total" {
				require.Equal(t, 1030, result.Usage.TotalTokens)
				require.Contains(t, body, `"prompt_tokens":987`)
				require.Contains(t, body, `"completion_tokens":43`)
				require.Contains(t, body, `"total_tokens":1030`)
			}
			if !tc.ok {
				require.NotContains(t, body, "discard-me")
				require.NotContains(t, body, `"id":"late"`)
				require.Empty(t, result)
				require.Contains(t, body, `"type":"server_error"`)
				require.NotContains(t, body, `"finish_reason":"stop"`)
			}
		})
	}
	require.ErrorIs(t, validAnswer(chat.Response{ReasoningContent: "plan", FinishReason: "stop"}), ErrChatResponseEmpty)
}

func TestAgentBadRequests(t *testing.T) {
	const paired = `{"role":"assistant","tool_calls":[{"id":"a"},{"id":"b"}]},{"role":"tool","tool_call_id":"b","content":"b"},{"role":"tool","tool_call_id":"a","content":"a"}`
	for _, api := range []bool{false, true} {
		ctl := OpenAIController{apiMode: api}
		for name, messages := range map[string]string{
			"valid":            paired,
			"missing":          strings.Split(paired, `,{"role":"tool"`)[0],
			"duplicate call":   strings.Replace(paired, `"id":"b"`, `"id":"a"`, 1),
			"duplicate result": strings.Replace(paired, `"tool_call_id":"b"`, `"tool_call_id":"a"`, 1),
			"orphan":           strings.Replace(paired, `"tool_call_id":"b"`, `"tool_call_id":"z"`, 1),
			"empty":            strings.Replace(paired, `"id":"a"`, `"id":""`, 1),
			"non-text":         strings.Replace(paired, `"content":"a"`, `"content":[{"type":"image_url","image_url":{"url":"test"}}]`, 1),
			"expired":          strings.ReplaceAll(paired, `"a"`, `"a.aidea.00000000-0000-0000-0000-000000000000"`),
			"o1":               paired,
		} {
			t.Run(fmt.Sprintf("%t/%s", api, name), func(t *testing.T) {
				sw, req, w := agentWriter(t, `{"stream":true,"messages":[`+messages+`]}`)
				ctl.configureCompletion(req, sw, "")
				if name == "o1" {
					req.Model = "o1-preview"
				}
				ok := ctl.prepareToolTurn(context.Background(), req, sw, 42)
				sw.Close()
				require.Equal(t, name == "valid", ok)
				if !ok {
					require.Equal(t, 400, w.Code)
					require.True(t, json.Valid(w.Body.Bytes()))
					require.Contains(t, w.Body.String(), `"type":"invalid_request_error"`)
				}
			})
		}
	}
}

func TestAgentAPIStreamDefault(t *testing.T) {
	for _, tc := range []struct {
		body, protocol string
		stream         bool
	}{
		{`{}`, "", true}, {`{"stream":false}`, "", false}, {`{}`, "openai", false}, {`{"reasoning_effort":"low"}`, "", false},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/", strings.NewReader(tc.body))
		sw, req, err := streamwriter.NewWithProtocol[chat.Request](false, false, r, w, true)
		require.NoError(t, err)
		(&OpenAIController{apiMode: true}).configureCompletion(req, sw, tc.protocol)
		require.Equal(t, tc.stream, req.Stream)
		require.NoError(t, sw.WriteStream(map[string]string{"field": "value"}))
		sw.Close()
		require.Equal(t, tc.stream, strings.Contains(w.Body.String(), "[DONE]"))
	}
	w := httptest.NewRecorder()
	_, _, err := streamwriter.NewWithProtocol[chat.Request](false, false, httptest.NewRequest("POST", "/", strings.NewReader("{")), w, true)
	require.Error(t, err)
	require.Equal(t, 400, w.Code)
	require.Contains(t, w.Body.String(), `"type":"invalid_request_error"`)
}

func TestAgentSearchAndHistory(t *testing.T) {
	ctl := OpenAIController{conf: &config.Config{EnableRecordChat: true}}
	req := &chat.Request{Flags: []string{"search"}, Messages: chat.Messages{
		{Role: "user", Content: "previous"}, {Role: "assistant", Content: "plan", ToolCalls: []chat.ToolCall{{ID: "id"}}},
		{Role: "tool", ToolCallID: "id", Content: "private result"},
	}}
	require.Zero(t, ctl.saveChatQuestion(context.Background(), &auth.User{}, req, nil))
	require.False(t, req.EnableSearch())
	require.Nil(t, searchRequest(req))
	require.Equal(t, "private result", req.AddContextToLastMessage("docs").Messages[2].Content)
	req.Messages = append(req.Messages, chat.Message{Role: "user", Content: "new question"})
	require.True(t, req.EnableSearch())
	search := searchRequest(req)
	require.Equal(t, "new question", search.Query)
	require.Len(t, search.Histories, 1)
	require.Equal(t, "previous", search.Histories[0].Content)
}

func TestAgentUsageBilling(t *testing.T) {
	ctl := OpenAIController{}
	mod := &repo.Model{Meta: repo.ModelMeta{InputPrice: 100, OutputPrice: 100, SearchPrice: 20}}
	req := &chat.Request{Model: "m", OpenAIProtocol: true, Flags: []string{"search"}, Messages: chat.Messages{
		{Role: "assistant", ToolCalls: []chat.ToolCall{{ID: "abc"}}}, {Role: "tool", ToolCallID: "abc", Content: "ok"},
	}}
	answer := chat.Response{ToolCalls: []chat.ToolCall{{ID: "abc"}}}
	plain := ctl.resolveConsumeQuota(req, answer, false, mod)
	require.Zero(t, plain.SearchPrice)
	id := "abc.sig." + base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("abcd1234", 1024)))
	req.Messages[0].ToolCalls[0].ID = id
	req.Messages[1].ToolCallID = id
	answer.ToolCalls[0].ID = id
	require.Equal(t, plain, ctl.resolveConsumeQuota(req, answer, false, mod))
	answer.Usage = &chat.Usage{PromptTokens: 71, CompletionTokens: 37, TotalTokens: 108}
	billed := ctl.resolveConsumeQuota(req, answer, false, mod)
	require.Equal(t, 71, billed.InputTokens)
	require.Equal(t, 37, billed.OutputTokens)
	require.Equal(t, completionUsage(req, answer).TotalTokens, billed.TotalTokens())
}

func TestAgentV2Baseline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"reasoning_content":"plan","reasoning":"other"}}]}

data: {"choices":[{"delta":{"content":"Hello world"},"finish_reason":"stop"}]}

data: [DONE]

`)
	}))
	defer srv.Close()
	ctl := OpenAIController{chat: chat.NewOpenAIChat(openai.NewOpenAIClient(&openai.Config{OpenAIServers: []string{srv.URL}, OpenAIKeys: []string{"test"}}, nil))}
	for _, flags := range []string{"", `"flags":["reasoning"],`} {
		for _, image := range []string{"", `,"multipart_content":[{"type":"text","text":"go"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]`} {
			w := httptest.NewRecorder()
			body := `{"model":"m",` + flags + `"messages":[{"role":"user","content":"go"` + image + `}]}`
			sw, req, err := streamwriter.New[chat.Request](false, false, httptest.NewRequest("POST", "/", strings.NewReader(body)), w)
			require.NoError(t, err)
			ctl.configureCompletion(req, sw, "")
			reply, think, err := ctl.handleChat(context.Background(), req, &auth.User{}, &auth.ClientInfo{Version: "2.1.0"}, sw, nil, 0, 0, 0, time.Now())
			sw.Close()
			require.NoError(t, err)
			require.Empty(t, think.Content)
			frames := strings.Split(strings.TrimSpace(w.Body.String()), "\n\n")
			require.Len(t, frames, 3)
			require.Contains(t, frames[0], "thinking-done")
			require.Contains(t, frames[1], `"id":"2"`)
			require.Contains(t, frames[1], "Hello world")
			require.Equal(t, "data: [DONE]", frames[2])
			require.NotContains(t, w.Body.String(), "plan")
			expected, err := chat.MessageTokenCount(chat.Messages{{Role: "assistant", Content: "Hello world"}}, req.Model)
			require.NoError(t, err)
			require.Equal(t, expected, ctl.resolveConsumeQuota(req, reply, false, &repo.Model{}).OutputTokens)
		}
	}
}

func TestAgentMissingLegacyThinking(t *testing.T) {
	for _, stream := range []bool{false, true} {
		sw, req, w := agentWriter(t, fmt.Sprintf(`{"model":"m","stream":%t,"messages":[{"role":"user","content":"go"},{"role":"assistant","tool_calls":[{"id":"abc.sig.c2ln","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"abc.sig.c2ln","content":"ok"}]}`, stream))
		ctl := OpenAIController{chat: chat.NewAnthropicChat(nil)}
		require.True(t, ctl.prepareToolTurn(context.Background(), req, sw, 42))
		_, _, _, abort := ctl.chatWithRetry(context.Background(), req, &auth.UserOptional{User: &auth.User{}}, nil, sw, nil, 0, time.Now(), 0, 1)
		sw.Close()
		require.True(t, abort)
		require.Equal(t, 400, w.Code)
		require.Contains(t, w.Body.String(), "reasoning_content")
		require.Contains(t, w.Body.String(), `"type":"invalid_request_error"`)
	}
}

func TestAgentPartialUsage(t *testing.T) {
	req := &chat.Request{Model: "m", OpenAIProtocol: true}
	for _, usage := range []chat.Usage{
		{PromptTokens: 5, TotalTokens: 12},
		{CompletionTokens: 7, TotalTokens: 12},
		{TotalTokens: 12},
		{PromptTokens: 5, CompletionTokens: 7},
	} {
		r := chat.Response{Text: "ok", Usage: &usage}
		got := completionUsage(req, r)
		require.Equal(t, 12, got.TotalTokens)
		require.Equal(t, got.TotalTokens, got.PromptTokens+got.CompletionTokens)
		if usage.CompletionTokens > 0 || usage.PromptTokens > 0 {
			require.Equal(t, 5, got.PromptTokens)
			require.Equal(t, 7, got.CompletionTokens)
		}
	}
}

func TestAgentClaudeV2FirstFrame(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"type":"message_start","message":{"usage":{"input_tokens":3}}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello world"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"message_stop"}

`)
	}))
	defer srv.Close()
	ctl := OpenAIController{chat: chat.NewAnthropicChat(anthropic.New(srv.URL, "test", srv.Client()))}
	w := httptest.NewRecorder()
	sw, req, err := streamwriter.New[chat.Request](false, false, httptest.NewRequest("POST", "/", strings.NewReader(`{"model":"claude","messages":[{"role":"user","content":"go"}]}`)), w)
	require.NoError(t, err)
	ctl.configureCompletion(req, sw, "")
	_, _, err = ctl.handleChat(context.Background(), req, &auth.User{}, &auth.ClientInfo{Version: "2.1.0"}, sw, nil, 0, 0, 0, time.Now())
	sw.Close()
	require.NoError(t, err)
	for _, frame := range strings.Split(w.Body.String(), "\n\n") {
		if strings.Contains(frame, "Hello world") {
			require.Contains(t, frame, `"id":"1"`)
			return
		}
	}
	t.Fatal(w.Body.String())
}

func TestAgentRetryBeforeStream(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"empty response", http.StatusOK},
		{"open failed", http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if attempts.Add(1) == 1 {
					w.WriteHeader(tc.status)
					if tc.status == http.StatusOK {
						fmt.Fprint(w, "data: [DONE]\n\n")
					}
					return
				}
				fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}

data: [DONE]

`)
			}))
			defer srv.Close()
			ctl := OpenAIController{chat: chat.NewOpenAIChat(openai.NewCompatibleClient(srv.URL, "test"))}
			sw, req, w := agentWriter(t, `{"model":"m","stream":true,"reasoning_effort":"low","messages":[{"role":"user","content":"go"}]}`)
			result, _, err, abort := ctl.chatWithRetry(context.Background(), req, &auth.UserOptional{User: &auth.User{}}, nil, sw, nil, 0, time.Now(), 0, 1)
			sw.Close()
			require.NoError(t, err)
			require.False(t, abort, w.Body.String())
			require.EqualValues(t, 2, attempts.Load())
			require.Equal(t, "ok", result.Text)
		})
	}
}

func TestAgentUsageRevisions(t *testing.T) {
	var result chat.Response
	mergeUsage(&result, chat.Response{Usage: &chat.Usage{CompletionTokens: 43, TotalTokens: 43}})
	mergeUsage(&result, chat.Response{Usage: &chat.Usage{CompletionTokens: 44}})
	require.Zero(t, result.Usage.TotalTokens)
	mergeUsage(&result, chat.Response{Usage: &chat.Usage{PromptTokens: 987, TotalTokens: 987}})
	require.Equal(t, 1031, result.Usage.TotalTokens)
	mergeUsage(&result, chat.Response{CompletionReported: true, Usage: &chat.Usage{}})
	require.Equal(t, 987, result.Usage.TotalTokens)
	require.Zero(t, result.OutputTokens)
	mergeUsage(&result, chat.Response{Usage: &chat.Usage{TotalTokens: 42}})
	require.Equal(t, 987, result.Usage.TotalTokens)
}
