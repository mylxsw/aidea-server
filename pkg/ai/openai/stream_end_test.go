package openai

import (
	"context"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	sdk "github.com/sashabaranov/go-openai"
	"github.com/stretchr/testify/require"
)

func TestAgentStreamEnd(t *testing.T) {
	for input, want := range map[string]bool{
		"data: [DONE]\r\n": true,
		"data: " + strings.Repeat("x", 80) + "\n\ndata:[DONE]\n": true,
		"data: [DONE] stray\n":             false,
		"data: [DON":                       false,
		"data: {\"content\":\"[DONE]\"}\n": false,
		": data: [DONE]\n":                 false,
	} {
		end := &streamEnd{}
		body := &observedBody{ReadCloser: io.NopCloser(iotest.OneByteReader(strings.NewReader(input))), end: end}
		data, err := io.ReadAll(body)
		require.NoError(t, err)
		require.Equal(t, input, string(data))
		require.Equal(t, want, end.done, input)
	}
}

func TestAgentUnconfiguredClient(t *testing.T) {
	for _, client := range []Client{NewOpenAIProxy(nil, nil), New(nil, nil)} {
		ctx := context.Background()
		req := sdk.ChatCompletionRequest{}
		_, err := client.CreateChatCompletion(ctx, req)
		require.ErrorIs(t, err, errNoClient)
		_, err = client.CreateChatCompletionStream(ctx, req)
		require.ErrorIs(t, err, errNoClient)
		_, err = client.ChatStream(ctx, req)
		require.ErrorIs(t, err, errNoClient)
	}
}
