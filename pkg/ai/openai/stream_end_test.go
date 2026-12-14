package openai

import (
	"io"
	"strings"
	"testing"
	"testing/iotest"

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
