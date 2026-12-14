package google

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/mylxsw/aidea-server/config"
	"github.com/mylxsw/aidea-server/pkg/misc"
	"github.com/mylxsw/aidea-server/pkg/proxy"
	"github.com/mylxsw/glacier/infra"
	"github.com/mylxsw/go-utils/array"
	"gopkg.in/resty.v1"
)

const (
	RoleUser  = "user"
	RoleModel = "model"
)

const (
	ModelGeminiPro       = "gemini-pro"
	ModelGeminiProVision = "gemini-pro-vision"
)

type GoogleAI struct {
	serverURL string
	apiKey    string

	client *http.Client
	resty  *resty.Client
}

func newGoogleAI(resolver infra.Resolver, conf *config.Config) *GoogleAI {
	client := &http.Client{Timeout: 180 * time.Second}
	restyClient := misc.RestyClient(2).SetTimeout(180 * time.Second)

	if conf.SupportProxy() && conf.GoogleAIAutoProxy {
		resolver.MustResolve(func(pp *proxy.Proxy) {
			transport := pp.BuildTransport()
			client.Transport = transport
			restyClient.SetTransport(transport)
		})
	}

	return &GoogleAI{
		serverURL: conf.GoogleAIServer,
		apiKey:    conf.GoogleAIKey,
		client:    client,
		resty:     restyClient,
	}
}

func NewGoogleAI(serverURL string, apiKey string) *GoogleAI {
	if serverURL == "" {
		serverURL = "https://generativelanguage.googleapis.com"
	}

	return &GoogleAI{
		serverURL: serverURL,
		apiKey:    apiKey,
		client:    http.DefaultClient,
		resty:     misc.RestyClient(2).SetTimeout(180 * time.Second),
	}
}

type Tool struct {
	FunctionDeclarations []Declaration `json:"functionDeclarations"`
}

type Declaration struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters,omitempty"`
}

type ToolConfig struct {
	Calling CallingConfig `json:"functionCallingConfig"`
}

type CallingConfig struct {
	Mode    string   `json:"mode"`
	Allowed []string `json:"allowedFunctionNames,omitempty"`
}

type ThinkingConfig struct {
	Budget          int  `json:"thinkingBudget"`
	IncludeThoughts bool `json:"includeThoughts"`
}

type FunctionCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

type FunctionResponse struct {
	ID       string          `json:"id,omitempty"`
	Name     string          `json:"name"`
	Response json.RawMessage `json:"response"`
}

type Request struct {
	Tools             []Tool            `json:"tools,omitempty"`
	ToolConfig        *ToolConfig       `json:"toolConfig,omitempty"`
	SystemInstruction *Message          `json:"systemInstruction,omitempty"`
	Contents          []Message         `json:"contents,omitempty"`
	SafetySettings    []SafetySetting   `json:"safetySettings,omitempty"`
	GenerationConfig  *GenerationConfig `json:"generationConfig,omitempty"`
}

func (req *Request) HasImage() bool {
	for _, content := range req.Contents {
		for _, part := range content.Parts {
			if part.InlineData != nil {
				return true
			}
		}
	}

	return false
}

type SafetySetting struct {
	Category  string `json:"category,omitempty"`
	Threshold string `json:"threshold,omitempty"`
}

type GenerationConfig struct {
	ThinkingConfig  *ThinkingConfig `json:"thinkingConfig,omitempty"`
	StopSequences   []string        `json:"stopSequences,omitempty"`
	Temperature     float64         `json:"temperature,omitempty"`
	MaxOutputTokens int             `json:"maxOutputTokens,omitempty"`
	TopP            float64         `json:"topP,omitempty"`
	TopK            int             `json:"topK,omitempty"`
}

type Message struct {
	Role  string        `json:"role,omitempty"`
	Parts []MessagePart `json:"parts,omitempty"`
}

type MessagePart struct {
	FunctionCall     *FunctionCall          `json:"functionCall,omitempty"`
	FunctionResponse *FunctionResponse      `json:"functionResponse,omitempty"`
	Thought          bool                   `json:"thought,omitempty"`
	Signature        string                 `json:"thoughtSignature,omitempty"`
	Text             string                 `json:"text,omitempty"`
	InlineData       *MessagePartInlineData `json:"inlineData,omitempty"`
}

type MessagePartInlineData struct {
	MimeType string `json:"mimeType,omitempty"`
	Data     string `json:"data,omitempty"`
}

type UsageMetadata struct {
	Prompt     int `json:"promptTokenCount"`
	Candidates int `json:"candidatesTokenCount"`
	Thoughts   int `json:"thoughtsTokenCount"`
	Total      int `json:"totalTokenCount"`
}

type Response struct {
	Usage          *UsageMetadata  `json:"usageMetadata,omitempty"`
	Candidates     []Candidate     `json:"candidates,omitempty"`
	PromptFeedback *PromptFeedback `json:"promptFeedback,omitempty"`
	Error          *ErrorResponse  `json:"error,omitempty"`
}

func (resp *Response) String() string {
	return array.Reduce(resp.Candidates, func(carry string, item Candidate) string {
		return carry + array.Reduce(
			item.Content.Parts,
			func(carry string, item MessagePart) string { return carry + item.Text },
			"",
		)
	}, "")
}

type Candidate struct {
	Content       Message        `json:"content,omitempty"`
	FinishReason  string         `json:"finishReason,omitempty"`
	Index         int            `json:"index,omitempty"`
	SafetyRatings []SafetyRating `json:"safetyRatings,omitempty"`
}

type SafetyRating struct {
	Category    string `json:"category,omitempty"`
	Probability string `json:"probability,omitempty"`
}

type PromptFeedback struct {
	SafetyRatings []SafetyRating `json:"safetyRatings,omitempty"`
}

type ErrorResponse struct {
	Code    int    `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
	Status  string `json:"status,omitempty"`
}

func (ai *GoogleAI) Chat(ctx context.Context, model string, req Request) (*Response, error) {
	resp, err := ai.resty.R().
		SetQueryParam("key", ai.apiKey).
		SetHeader("Content-Type", "application/json").
		SetBody(req).
		SetContext(ctx).
		Post(fmt.Sprintf("%s/v1beta/models/%s:generateContent", ai.serverURL, model))
	if err != nil {
		return nil, err
	}

	respData := resp.Body()

	var chatResponse Response
	if err := json.Unmarshal(respData, &chatResponse); err != nil {
		return nil, err
	}

	if resp.StatusCode() != http.StatusOK {
		if chatResponse.Error == nil {
			return nil, fmt.Errorf("chat failed, status code: %d", resp.StatusCode())
		}
		return nil, fmt.Errorf("chat failed, status code: %d, %s", resp.StatusCode(), chatResponse.Error.Message)
	}

	return &chatResponse, nil
}

func (ai *GoogleAI) ChatStream(ctx context.Context, model string, req Request) (<-chan Response, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(
		ctx,
		"POST",
		fmt.Sprintf("%s/v1beta/models/%s:streamGenerateContent?key=%s", ai.serverURL, model, ai.apiKey),
		bytes.NewReader(body),
	)
	if err != nil {
		return nil, err
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("Cache-Control", "no-cache")
	httpReq.Header.Set("Connection", "keep-alive")

	httpResp, err := ai.client.Do(httpReq)
	if err != nil {
		return nil, err
	}

	if httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusBadRequest {
		defer httpResp.Body.Close()
		respBody, _ := io.ReadAll(httpResp.Body)
		var chatResponse []Response
		if err := json.Unmarshal(respBody, &chatResponse); err != nil {
			return nil, err
		}

		if len(chatResponse) == 0 || chatResponse[0].Error == nil {
			return nil, fmt.Errorf("chat failed, status code: %d", httpResp.StatusCode)
		}

		return nil, fmt.Errorf("chat failed, status code: %d, %s", httpResp.StatusCode, chatResponse[0].Error.Message)
	}

	res := make(chan Response)
	go func() {
		defer func() {
			_ = httpResp.Body.Close()
			close(res)
		}()

		emit := func(r Response) bool {
			select {
			case <-ctx.Done():
				return false
			case res <- r:
				return true
			}
		}
		if err := decodeStream(httpResp.Body, strings.HasPrefix(httpResp.Header.Get("Content-Type"), "text/event-stream"), emit); err != nil {
			emit(Response{Error: &ErrorResponse{Status: "decode_error", Code: 500, Message: err.Error()}})
		}
	}()
	return res, nil
}

// Google returns a JSON array by default. Compatible gateways can send SSE.
func decodeStream(body io.Reader, sse bool, emit func(Response) bool) error {
	if sse {
		scanner := bufio.NewScanner(body)
		scanner.Buffer(nil, 16<<20)
		for scanner.Scan() {
			data, ok := strings.CutPrefix(scanner.Text(), "data:")
			if !ok {
				continue
			}
			data = strings.TrimSpace(data)
			if data == "[DONE]" {
				return nil
			}
			var r Response
			if err := json.Unmarshal([]byte(data), &r); err != nil {
				return err
			}
			if !emit(r) {
				return nil
			}
		}
		return scanner.Err()
	}
	dec := json.NewDecoder(body)
	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		return fmt.Errorf("invalid Gemini stream")
	}
	for dec.More() {
		var r Response
		if err := dec.Decode(&r); err != nil {
			return err
		}
		if !emit(r) {
			return nil
		}
	}
	_, err := dec.Token()
	return err
}
