package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/mylxsw/aidea-server/config"
	sdk "github.com/sashabaranov/go-openai"
)

type Config struct {
	Enable             bool
	OpenAIAzure        bool
	OpenAIAPIVersion   string
	OpenAIOrganization string
	OpenAIServers      []string
	OpenAIKeys         []string
	AutoProxy          bool
	Header             http.Header
}

func parseMainConfig(conf *config.Config) *Config {
	return &Config{
		Enable:             conf.EnableOpenAI,
		OpenAIAzure:        conf.OpenAIAzure,
		OpenAIAPIVersion:   conf.OpenAIAPIVersion,
		OpenAIOrganization: conf.OpenAIOrganization,
		OpenAIServers:      conf.OpenAIServers,
		OpenAIKeys:         conf.OpenAIKeys,
		AutoProxy:          conf.OpenAIAutoProxy,
	}
}

func parseBackupConfig(conf *config.Config) *Config {
	return &Config{
		Enable:             conf.EnableFallbackOpenAI,
		OpenAIAzure:        conf.FallbackOpenAIAzure,
		OpenAIAPIVersion:   conf.FallbackOpenAIAPIVersion,
		OpenAIOrganization: conf.FallbackOpenAIOrganization,
		OpenAIServers:      conf.FallbackOpenAIServers,
		OpenAIKeys:         conf.FallbackOpenAIKeys,
		AutoProxy:          conf.FallbackOpenAIAutoProxy,
	}
}

func parseDalleConfig(conf *config.Config) *Config {
	if conf.DalleUsingOpenAISetting {
		return &Config{
			Enable:             conf.EnableOpenAI && conf.EnableOpenAIDalle,
			OpenAIAzure:        conf.OpenAIAzure,
			OpenAIAPIVersion:   conf.OpenAIAPIVersion,
			OpenAIOrganization: conf.OpenAIOrganization,
			OpenAIServers:      conf.OpenAIServers,
			OpenAIKeys:         conf.OpenAIKeys,
			AutoProxy:          conf.OpenAIAutoProxy,
		}
	}

	return &Config{
		Enable:             conf.EnableOpenAIDalle,
		OpenAIAzure:        conf.OpenAIDalleAzure,
		OpenAIAPIVersion:   conf.OpenAIDalleAPIVersion,
		OpenAIOrganization: conf.OpenAIDalleOrganization,
		OpenAIServers:      conf.OpenAIDalleServers,
		OpenAIKeys:         conf.OpenAIDalleKeys,
		AutoProxy:          conf.OpenAIDalleAutoProxy,
	}
}

type CustomRequestTransport struct {
	Origin http.RoundTripper
	Header http.Header
}

func (t *CustomRequestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if indexes, ok := req.Context().Value(emptyResultsKey{}).([]int); ok && req.Body != nil {
		defer req.Body.Close()
		var body map[string]json.RawMessage
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return nil, err
		}
		var messages []map[string]json.RawMessage
		if err := json.Unmarshal(body["messages"], &messages); err != nil {
			return nil, err
		}
		for _, i := range indexes {
			if i < len(messages) {
				messages[i]["content"] = json.RawMessage(`""`)
			}
		}
		body["messages"], _ = json.Marshal(messages)
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		req = req.Clone(req.Context())
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(raw)), nil }
		req.Body, _ = req.GetBody()
		req.ContentLength = int64(len(raw))
	}
	for k, v := range t.Header {
		req.Header.Set(k, v[0])
	}

	resp, err := t.Origin.RoundTrip(req)
	if err == nil {
		if end, ok := req.Context().Value(streamEndKey{}).(*streamEnd); ok {
			resp.Body = &observedBody{ReadCloser: resp.Body, end: end}
		}
	}
	return resp, err
}

func NewCustomRequestTransport(origin http.RoundTripper, header http.Header) *CustomRequestTransport {
	return &CustomRequestTransport{Origin: origin, Header: header}
}

// The pinned SDK omits empty content, but a tool result must include content
// even when the tool produced no output. Only those requests need a wire fix.
type emptyResultsKey struct{}

func toolContext(ctx context.Context, request sdk.ChatCompletionRequest) context.Context {
	var indexes []int
	for i, m := range request.Messages {
		if m.Role == "tool" && m.Content == "" && len(m.MultiContent) == 0 {
			indexes = append(indexes, i)
		}
	}
	if len(indexes) > 0 {
		return context.WithValue(ctx, emptyResultsKey{}, indexes)
	}
	return ctx
}

func NewCompatibleClient(baseURL, key string) Client {
	cfg := sdk.DefaultConfig(key)
	cfg.BaseURL = baseURL
	cfg.HTTPClient = &http.Client{Transport: NewCustomRequestTransport(http.DefaultTransport, nil)}
	return New(nil, []*sdk.Client{sdk.NewClientWithConfig(cfg)})
}

// The SDK returns io.EOF for both a transport EOF and data: [DONE].
// Observe only short SSE lines, even when the marker spans multiple reads.
type streamEndKey struct{}
type streamEnd struct{ done bool }
type observedBody struct {
	io.ReadCloser
	end  *streamEnd
	line [32]byte
	size int
}

func (b *observedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	data := p[:n]
	for len(data) > 0 && !b.end.done {
		line, rest, complete := bytes.Cut(data, []byte{'\n'})
		b.size += copy(b.line[b.size:], line)
		if !complete {
			break
		}
		if b.size < len(b.line) {
			value, isData := bytes.CutPrefix(bytes.TrimSpace(b.line[:b.size]), []byte("data:"))
			b.end.done = isData && bytes.Equal(bytes.TrimSpace(value), []byte("[DONE]"))
		}
		b.size = 0
		data = rest
	}
	return n, err
}
