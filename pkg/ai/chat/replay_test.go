package chat

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mylxsw/aidea-server/pkg/ai/anthropic"
	oai "github.com/mylxsw/aidea-server/pkg/ai/openai"
	"github.com/redis/go-redis/v9"
	"github.com/sashabaranov/go-openai"
	"github.com/stretchr/testify/require"
)

func TestAgentThinkingReplay(t *testing.T) {
	sig := strings.Repeat("abcd1234", 1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q anthropic.MessageRequest
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
			return
		}
		if !q.Stream {
			fmt.Fprintf(w, `{"content":[{"type":"thinking","thinking":"first","signature":"%s"},{"type":"text","text":"checking"},{"type":"redacted_thinking","data":"opaque"},{"type":"thinking","thinking":"second","signature":"s2"},{"type":"tool_use","id":"x","name":"lookup","input":{}},{"type":"thinking","thinking":"tail","signature":"s3"},{"type":"thinking","thinking":"","signature":"hidden"}],"stop_reason":"tool_use"}`, sig)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, `data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"f"}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"irst"}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"%s"}}

data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}

data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"checking"}}

data: {"type":"content_block_start","index":2,"content_block":{"type":"redacted_thinking","data":"opaque"}}

data: {"type":"content_block_start","index":3,"content_block":{"type":"thinking","thinking":"second"}}

data: {"type":"content_block_delta","index":3,"delta":{"type":"signature_delta","signature":"s"}}

data: {"type":"content_block_delta","index":3,"delta":{"type":"signature_delta","signature":"2"}}

data: {"type":"content_block_start","index":4,"content_block":{"type":"tool_use","id":"x","name":"lookup","input":{}}}

data: {"type":"content_block_stop","index":4}

data: {"type":"content_block_start","index":5,"content_block":{"type":"thinking","thinking":"tail","signature":"s3"}}

data: {"type":"content_block_start","index":6,"content_block":{"type":"thinking","thinking":""}}

data: {"type":"content_block_delta","index":6,"delta":{"type":"signature_delta","signature":"hidden"}}

data: {"type":"message_stop"}

`, sig)
	}))
	defer srv.Close()
	ctx := context.Background()
	adapter := NewAnthropicChat(anthropic.New(srv.URL, "test", srv.Client()))
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", streaming), func(t *testing.T) {
			req := agentRequest(t)
			req.BindReplay(7, nil)
			first := req.Clone()
			first.Messages = first.Messages[:1]
			var result Response
			if streaming {
				stream, err := adapter.ChatStream(ctx, first)
				require.NoError(t, err)
				for part := range stream {
					require.Empty(t, part.ErrorCode)
					result.Text += part.Text
					result.ReasoningContent += part.ReasoningContent
					if len(part.ToolCalls) > 0 && part.ToolCalls[0].ID != "" {
						result.ToolCalls = part.ToolCalls
					}
					if part.StreamEnd {
						result.StreamEnd = true
					}
				}
				require.True(t, result.StreamEnd)
			} else {
				r, err := adapter.Chat(ctx, first)
				require.NoError(t, err)
				result = *r
			}
			require.Equal(t, "firstsecondtail", result.ReasoningContent)
			require.Equal(t, "checking", result.Text)
			require.Len(t, result.ToolCalls, 1)
			id := result.ToolCalls[0].ID
			require.Less(t, len(id), 64)
			require.Contains(t, id, replayMarker)
			// The Harness only echoes the ID, arguments and visible assistant text.
			req.Messages[1].Content = result.Text
			req.Messages[1].ReasoningContent = ""
			req.Messages[1].ToolCalls[0].ID = id
			req.Messages[2].ToolCallID = id
			require.NoError(t, req.RestoreTools(ctx))
			require.Equal(t, "firstsecondtail", req.Messages[1].ReasoningContent)
			native, err := NewAnthropicChat(nil).initRequest(req)
			require.NoError(t, err)
			blocks := native.Messages[1].Content
			require.Len(t, blocks, 7)
			require.NotNil(t, blocks[6].Thinking)
			require.Empty(t, *blocks[6].Thinking)
			require.Equal(t, "hidden", blocks[6].Signature)
			require.Equal(t, "tail", *blocks[5].Thinking)
			require.Equal(t, "s3", blocks[5].Signature)
			require.Equal(t, "first", *blocks[0].Thinking)
			require.Equal(t, sig, blocks[0].Signature)
			require.Equal(t, "checking", blocks[1].Text)
			require.Equal(t, "opaque", blocks[2].Data)
			require.Equal(t, "second", *blocks[3].Thinking)
			require.Equal(t, "s2", blocks[3].Signature)
			require.Equal(t, "x", blocks[4].ID)
			require.Equal(t, "x", native.Messages[2].Content[0].ToolUseID)
			require.Equal(t, "x", req.Messages.ToLogEntry()[1].ToolCalls[0].ID)
			req.BindReplay(8, nil)
			require.ErrorIs(t, req.RestoreTools(ctx), ErrInvalidRequest)
		})
	}
}

func signedCallID(id, signature string) string {
	if signature == "" {
		return id
	}
	return id + ".sig." + base64.RawURLEncoding.EncodeToString([]byte(signature))
}

func TestAgentLegacySignature(t *testing.T) {
	req := agentRequest(t)
	plain, err := req.InputTokenCount()
	require.NoError(t, err)
	signature := strings.Repeat("abcd1234", 1024)
	setID := func(id string) {
		req.Messages[1].ToolCalls[0].ID = id
		req.Messages[2].ToolCallID = id
	}
	setID(signedCallID("x", signature))
	signed, err := req.InputTokenCount()
	require.NoError(t, err)
	require.Equal(t, plain, signed)
	_, _, err = req.FixContextWindow(ChatTestClient{}, 3, 200000, 5000)
	require.NoError(t, err)
	log := req.Messages.ToLogEntry()
	require.Equal(t, "x", log[1].ToolCalls[0].ID)
	require.Equal(t, "x", log[2].ToolCallID)
	native, err := NewAnthropicChat(nil).initRequest(req)
	require.NoError(t, err)
	require.Equal(t, signature, native.Messages[1].Content[0].Signature)
	req.Messages[1].ReasoningContent = ""
	_, err = NewAnthropicChat(nil).initRequest(req)
	require.ErrorIs(t, err, ErrInvalidRequest)
	require.ErrorContains(t, err, "reasoning_content")
	setID("x.sig.!!")
	require.ErrorIs(t, req.ValidateTools(), ErrInvalidRequest)
	huge := strings.Repeat("a", maxReplaySize+1)
	setID(signedCallID("x", huge))
	require.ErrorIs(t, req.ValidateTools(), ErrInvalidRequest)
	_, err = req.replay.save(context.Background(), "x", nativeReplay{Signature: huge})
	require.Error(t, err)
}

func TestAgentTextParts(t *testing.T) {
	req := agentRequest(t)
	require.NoError(t, json.Unmarshal([]byte(`{"role":"tool","tool_call_id":"x","content":[{"type":"text","text":"first "},{"type":"text","text":"second"}]}`), &req.Messages[2]))
	req = req.Init().Clone().Purification()
	parts := completionRequest(req).Messages[2].MultiContent
	require.Len(t, parts, 2)
	require.Equal(t, "first second", parts[0].Text+parts[1].Text)
	a, err := NewAnthropicChat(nil).initRequest(req)
	require.NoError(t, err)
	require.Equal(t, "first second", *a.Messages[2].Content[0].Content)
	g, err := NewGoogleChat(nil).initRequest(req)
	require.NoError(t, err)
	require.JSONEq(t, `{"result":"first second"}`, string(g.Contents[2].Parts[0].FunctionResponse.Response))
	req.Messages[2].MultipartContents[1].Type = "input_audio"
	require.ErrorIs(t, req.ValidateTools(), ErrInvalidRequest)
}

func TestAgentO1Preflight(t *testing.T) {
	req := agentRequest(t)
	req.Model = "o1-mini"
	client := NewOpenAIChat(oai.NewCompatibleClient("http://invalid.invalid", "test"))
	_, err := client.Chat(context.Background(), req)
	require.ErrorIs(t, err, ErrInvalidRequest)
	_, err = client.ChatStream(context.Background(), req)
	require.ErrorIs(t, err, ErrInvalidRequest)
}

func TestAgentLegacyReasoningChannels(t *testing.T) {
	send := func(context.Context, openai.ChatCompletionRequest) (<-chan oai.ChatStreamResponse, error) {
		out := make(chan oai.ChatStreamResponse, 2)
		out <- oai.ChatStreamResponse{ChatResponse: &openai.ChatCompletionStreamResponse{Choices: []openai.ChatCompletionStreamChoice{{Delta: openai.ChatCompletionStreamChoiceDelta{Reasoning: "router", ReasoningContent: "deepseek"}}}}}
		out <- oai.ChatStreamResponse{Done: true}
		close(out)
		return out, nil
	}
	for mode, want := range map[reasoningMode]string{legacyText: "", legacyRouter: "router", legacyDeepSeek: "deepseek", standardReasoning: "deepseek"} {
		stream, err := completeStream(context.Background(), openai.ChatCompletionRequest{}, mode, send)
		require.NoError(t, err)
		require.Equal(t, want, (<-stream).ReasoningContent)
		require.Equal(t, mode == standardReasoning, (<-stream).StreamEnd)
	}
}

// Exercise the production storage path without touching an existing Redis DB.
func TestAgentReplayRedis(t *testing.T) {
	server, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skip("redis-server is not installed")
	}
	dir, err := os.MkdirTemp(".", ".redis-test-")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "r.sock")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, server, "--port", "0", "--unixsocket", "r.sock", "--unixsocketperm", "700", "--save", "", "--appendonly", "no")
	cmd.Dir = dir
	require.NoError(t, cmd.Start())
	defer func() { cancel(); _ = cmd.Wait() }()
	db := redis.NewClient(&redis.Options{Network: "unix", Addr: socket, MaxRetries: -1})
	defer db.Close()
	require.Eventually(t, func() bool { return db.Ping(ctx).Err() == nil }, 3*time.Second, 20*time.Millisecond)
	req := agentRequest(t)
	req.BindReplay(1, db)
	state := nativeReplay{Signature: strings.Repeat("s", 8192)}
	id, err := req.replay.save(ctx, "x", state)
	require.NoError(t, err)
	ttl, err := db.TTL(ctx, req.replay.key(id)).Result()
	require.NoError(t, err)
	require.InDelta(t, replayTTL.Seconds(), ttl.Seconds(), 2)
	req.Messages[1].ToolCalls[0].ID = id
	req.Messages[2].ToolCallID = id
	require.NoError(t, req.RestoreTools(ctx))
	require.Equal(t, state, req.restored[id])
	req.BindReplay(2, db)
	require.ErrorIs(t, req.RestoreTools(ctx), ErrInvalidRequest)
	req.BindReplay(1, db)
	require.NoError(t, db.Del(ctx, req.replay.key(id)).Err())
	require.ErrorIs(t, req.RestoreTools(ctx), ErrInvalidRequest)
	for _, block := range []anthropic.MessageContent{
		{Type: "thinking", Signature: "sig"},
		{Type: "thinking", Thinking: new(string)},
		{Type: "redacted_thinking"},
		{Type: "unknown"},
		{Type: "text"},
		{Type: "tool_use"},
	} {
		corrupt := nativeReplay{Blocks: []anthropic.MessageContent{block, {Type: "tool_use", ID: "x"}}}
		require.ErrorIs(t, req.replay.put(ctx, id, corrupt), ErrInvalidRequest)
		raw, err := json.Marshal(corrupt)
		require.NoError(t, err)
		require.NoError(t, db.Set(ctx, req.replay.key(id), raw, replayTTL).Err())
		require.ErrorIs(t, req.RestoreTools(ctx), ErrInvalidRequest)
	}
}

func TestAgentCancelIdleStream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := completeStream(ctx, openai.ChatCompletionRequest{}, standardReasoning, func(context.Context, openai.ChatCompletionRequest) (<-chan oai.ChatStreamResponse, error) {
		return make(chan oai.ChatStreamResponse), nil
	})
	require.NoError(t, err)
	cancel()
	select {
	case _, ok := <-stream:
		require.False(t, ok)
	case <-time.After(time.Second):
		t.Fatal("idle stream did not close on cancellation")
	}
}

func TestAgentClaudeThinkingDeltaPresence(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		valid       bool
	}{
		{"missing", "", false},
		{"null", `,"thinking":null`, false},
		{"explicit empty", `,"thinking":""`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, `data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta"%s}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"s1"}}

data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"x","name":"lookup","input":{}}}

data: {"type":"content_block_stop","index":1}

data: {"type":"message_stop"}

`, tc.field)
			}))
			defer srv.Close()
			ctx := context.Background()
			req := agentRequest(t)
			first := req.Clone()
			first.Messages = first.Messages[:1]
			adapter := NewAnthropicChat(anthropic.New(srv.URL, "test", srv.Client()))
			stream, err := adapter.ChatStream(ctx, first)
			require.NoError(t, err)
			var last Response
			var id string
			for part := range stream {
				if len(part.ToolCalls) > 0 && part.ToolCalls[0].ID != "" {
					id = part.ToolCalls[0].ID
				}
				last = part
			}
			require.Contains(t, id, replayMarker)
			req.Messages[1].ToolCalls[0].ID = id
			req.Messages[2].ToolCallID = id
			if !tc.valid {
				require.Equal(t, "replay_error", last.ErrorCode)
				require.False(t, last.StreamEnd)
				require.ErrorIs(t, req.RestoreTools(ctx), ErrInvalidRequest)
				return
			}
			require.True(t, last.StreamEnd)
			require.NoError(t, req.RestoreTools(ctx))
			block := req.restored[id].Blocks[0]
			require.NotNil(t, block.Thinking)
			require.Empty(t, *block.Thinking)
			require.Equal(t, "s1", block.Signature)
		})
	}
}

func TestAgentSingleCandidate(t *testing.T) {
	for _, indexes := range [][]int{{0, 0}, {0, 1}, {1}} {
		var data openai.ChatCompletionResponse
		var chunk openai.ChatCompletionStreamResponse
		for _, idx := range indexes {
			data.Choices = append(data.Choices, openai.ChatCompletionChoice{Index: idx})
			chunk.Choices = append(chunk.Choices, openai.ChatCompletionStreamChoice{Index: idx})
		}
		_, err := complete(context.Background(), openai.ChatCompletionRequest{}, func(context.Context, openai.ChatCompletionRequest) (openai.ChatCompletionResponse, error) {
			return data, nil
		})
		require.ErrorIs(t, err, oai.ErrUnexpectedChoices)
		stream, err := completeStream(context.Background(), openai.ChatCompletionRequest{}, standardReasoning, func(context.Context, openai.ChatCompletionRequest) (<-chan oai.ChatStreamResponse, error) {
			ch := make(chan oai.ChatStreamResponse, 1)
			ch <- oai.ChatStreamResponse{ChatResponse: &chunk}
			close(ch)
			return ch, nil
		})
		require.NoError(t, err)
		require.Equal(t, "INVALID_CHOICES", (<-stream).ErrorCode)
	}
}
