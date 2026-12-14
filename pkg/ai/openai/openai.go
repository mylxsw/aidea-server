package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"strings"

	"github.com/mylxsw/aidea-server/pkg/misc"
	"github.com/mylxsw/asteria/log"

	"github.com/mylxsw/go-utils/array"
	"github.com/pkoukk/tiktoken-go"
	"github.com/sashabaranov/go-openai"
)

// SelectBestModel 根据字数选择最合适的模型
func SelectBestModel(model string, tokenCount int) string {
	if strings.HasPrefix(model, "gpt-3.5-turbo-16k") && tokenCount <= 4000 {
		return "gpt-3.5-turbo"
	}

	if strings.HasPrefix(model, "gpt-4-32k") && tokenCount <= 8000 {
		return "gpt-4"
	}

	return model
}

// ModelMaxContextSize 模型最大上下文长度
// https://platform.openai.com/docs/models/overview
func ModelMaxContextSize(model string) int {
	switch model {
	case "gpt-3.5-turbo", "gpt-3.5-turbo-0613", "gpt-3.5-turbo-instruct":
		return 3500
	case "gpt-3.5-turbo-16k", "gpt-3.5-turbo-16k-0613":
		return 3500 * 4
	case "gpt-4", "gpt-4-0613":
		return 7500
	case "gpt-4-32k", "gpt-4-32k-0613":
		return 3500 * 8
	case "gpt-3.5-turbo-1106":
		return 16385 - 4096
	case "gpt-4-1106-preview", "gpt-4-vision-preview":
		return 128000 - 4096
	}

	return 3500
}

// ReduceChatCompletionMessages 递归减少对话上下文
func ReduceChatCompletionMessages(messages []openai.ChatCompletionMessage, model string, maxTokens int) ([]openai.ChatCompletionMessage, int, error) {
	num, err := NumTokensFromMessages(messages, model)
	if err != nil {
		return nil, 0, fmt.Errorf("NumTokensFromMessages: %v", err)
	}

	if num <= maxTokens {
		return messages, num, nil
	}

	if len(messages) <= 1 {
		return nil, 0, errors.New("对话上下文过长，无法继续生成")
	}

	return ReduceChatCompletionMessages(messages[1:], model, maxTokens)
}

// WordCountForChatCompletionMessages 计算对话上下文的字数
func WordCountForChatCompletionMessages(messages []openai.ChatCompletionMessage) int64 {
	var count int64
	for _, msg := range messages {
		count += misc.WordCount(msg.Content)
	}

	return count
}

// NumTokensFromMessages 计算对话上下文的 token 数量
func NumTokensFromMessages(messages []openai.ChatCompletionMessage, model string) (numTokens int, err error) {
	switch model {
	case "gpt-3.5-turbo-0613", "gpt-3.5-turbo-1106", "gpt-3.5-turbo-16k-0613", "gpt-3.5-turbo-16k", "gpt-3.5-turbo-instruct":
		model = "gpt-3.5-turbo"
	case "gpt-4-0613", "gpt-4-32k", "gpt-4-1106-preview", "gpt-4-vision-preview", "gpt-4-32k-0613":
		model = "gpt-4"
	case "gpt-3.5-turbo", "gpt-4":
	default:
		model = "gpt-3.5-turbo"
	}

	tkm, err := tiktoken.EncodingForModel(model)
	if err != nil {
		return 0, fmt.Errorf("EncodingForModel: %v", err)
	}

	var tokensPerMessage int
	var tokensPerName int
	if strings.HasPrefix(model, "gpt-3.5-turbo") {
		tokensPerMessage = 4
		tokensPerName = -1
	} else if strings.HasPrefix(model, "gpt-4") {
		tokensPerMessage = 3
		tokensPerName = 1
	} else {
		tokensPerMessage = 3
		tokensPerName = 1
	}

	for _, message := range messages {
		numTokens += tokensPerMessage
		numTokens += len(tkm.Encode(message.Content, nil, nil))
		numTokens += len(tkm.Encode(message.Role, nil, nil))
		numTokens += len(tkm.Encode(message.Name, nil, nil))
		if message.Name != "" {
			numTokens += tokensPerName
		}
	}
	numTokens += 3
	return numTokens, nil
}

type realClientImpl struct {
	conf    *Config
	clients []*openai.Client
}

func New(conf *Config, clients []*openai.Client) Client {
	return &realClientImpl{clients: clients, conf: conf}
}

// client 随机返回一个 OpenAI Client
func (client *realClientImpl) client(model string) *openai.Client {
	return client.clients[rand.Intn(len(client.clients))]
}

func (client *realClientImpl) CreateChatCompletion(ctx context.Context, request openai.ChatCompletionRequest) (response openai.ChatCompletionResponse, err error) {
	if len(client.clients) == 0 {
		return response, errNoClient
	}
	if log.DebugEnabled() {
		log.F(log.M{"model": request.Model}).Debug("create chat completion")
	}
	return client.client(request.Model).CreateChatCompletion(toolContext(ctx, request), request)
}

func (client *realClientImpl) CreateChatCompletionStream(ctx context.Context, request openai.ChatCompletionRequest) (stream *openai.ChatCompletionStream, err error) {
	if len(client.clients) == 0 {
		return nil, errNoClient
	}
	if log.DebugEnabled() {
		log.F(log.M{"model": request.Model}).Debug("create chat completion stream")
	}

	return client.client(request.Model).CreateChatCompletionStream(toolContext(ctx, request), request)
}

type ChatStreamResponse struct {
	PromptReported     bool   `json:"-"`
	CompletionReported bool   `json:"-"`
	Done               bool   `json:"-"`
	Code               string `json:"code,omitempty"`
	ErrorMessage       string `json:"error_message,omitempty"`
	ChatResponse       *openai.ChatCompletionStreamResponse
}

var ErrUnexpectedChoices = errors.New("expected a single upstream choice at index zero")

// A frame can carry usage without choices. Parallel calls belong in one
// delta, never in separate choices, even when both claim index zero.
func SingleStreamChoice(choices []openai.ChatCompletionStreamChoice) (*openai.ChatCompletionStreamChoice, error) {
	if len(choices) == 0 {
		return nil, nil
	}
	if len(choices) != 1 || choices[0].Index != 0 {
		return nil, ErrUnexpectedChoices
	}
	return &choices[0], nil
}

type legacyStreamKey struct{}

// V2 providers historically closed the connection without a DONE marker.
func LegacyStreamContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, legacyStreamKey{}, true)
}

// Recv drops unknown fields and the SDK only recognizes errors at the
// beginning of the JSON object. Decode the envelope before forwarding it.
func readChunk(stream *openai.ChatCompletionStream, finished bool) (ChatStreamResponse, error) {
	var frame struct {
		openai.ChatCompletionStreamResponse
		Error *json.RawMessage `json:"error"`
		// The SDK uses ints, which lose the distinction between zero and absent.
		Usage *struct {
			openai.Usage
			Prompt     *int `json:"prompt_tokens"`
			Completion *int `json:"completion_tokens"`
		} `json:"usage"`
	}
	raw, err := stream.RecvRaw()
	if err != nil {
		return ChatStreamResponse{}, err
	}
	if err = json.Unmarshal(raw, &frame); err != nil {
		return ChatStreamResponse{}, err
	}
	if frame.Error != nil {
		return ChatStreamResponse{}, errors.New("upstream stream error")
	}
	if finished && (len(frame.Choices) != 0 || frame.Usage == nil) {
		return ChatStreamResponse{}, errors.New("unexpected chunk after finish")
	}
	choice, err := SingleStreamChoice(frame.Choices)
	if err != nil {
		return ChatStreamResponse{}, err
	}
	if choice != nil {
		switch choice.FinishReason {
		case "", "stop", "length", "tool_calls", "content_filter", "function_call":
		default:
			return ChatStreamResponse{}, errors.New("invalid upstream finish reason")
		}
	}
	chunk := ChatStreamResponse{ChatResponse: &frame.ChatCompletionStreamResponse}
	if u := frame.Usage; u != nil {
		chunk.ChatResponse.Usage = &u.Usage
		if u.Prompt != nil {
			chunk.PromptReported = true
			u.PromptTokens = *u.Prompt
		}
		if u.Completion != nil {
			chunk.CompletionReported = true
			u.CompletionTokens = *u.Completion
		}
	}
	return chunk, nil
}

func (client *realClientImpl) ChatStream(ctx context.Context, request openai.ChatCompletionRequest) (<-chan ChatStreamResponse, error) {
	end := &streamEnd{}
	ctx = context.WithValue(ctx, streamEndKey{}, end)
	stream, err := client.CreateChatCompletionStream(ctx, request)
	if err != nil {
		return nil, err
	}

	res := make(chan ChatStreamResponse)

	go func() {
		defer func() {
			close(res)
			stream.Close()
		}()

		finished := false
		for {
			response, err := readChunk(stream, finished)
			if errors.Is(err, io.EOF) && !end.done && ctx.Value(legacyStreamKey{}) == nil {
				err = io.ErrUnexpectedEOF
			}
			if errors.Is(err, io.EOF) {
				if !finished && end.done {
					select {
					case <-ctx.Done():
					case res <- ChatStreamResponse{Done: true}:
					}
				}
				return
			}

			if err != nil {
				select {
				case <-ctx.Done():
				case res <- ChatStreamResponse{Code: "READ_STREAM_FAILED", ErrorMessage: err.Error()}:
				}
				return
			}

			if choices := response.ChatResponse.Choices; len(choices) == 1 && choices[0].FinishReason != "" {
				finished = true
			}
			select {
			case <-ctx.Done():
				return
			case res <- response:
			}
		}
	}()

	return res, nil
}

func (client *realClientImpl) CreateImage(ctx context.Context, request openai.ImageRequest) (response openai.ImageResponse, err error) {
	return client.client("dall-e").CreateImage(ctx, request)
}

func (client *realClientImpl) CreateTranscription(ctx context.Context, request openai.AudioRequest) (response openai.AudioResponse, err error) {
	return client.client("audio").CreateTranscription(ctx, request)
}

func (client *realClientImpl) CreateSpeech(ctx context.Context, request openai.CreateSpeechRequest) (response io.ReadCloser, err error) {
	return client.client("audio").CreateSpeech(ctx, request)
}

func (client *realClientImpl) QuickAsk(ctx context.Context, prompt string, question string, maxTokenCount int) (string, error) {
	if client.conf != nil && !client.conf.Enable {
		return question, nil
	}

	var messages []openai.ChatCompletionMessage
	if prompt != "" {
		messages = append(messages, openai.ChatCompletionMessage{Content: prompt, Role: openai.ChatMessageRoleSystem})
	}

	messages = append(messages, openai.ChatCompletionMessage{Content: question, Role: openai.ChatMessageRoleUser})

	req := openai.ChatCompletionRequest{
		Model:       "gpt-4o-mini",
		MaxTokens:   maxTokenCount,
		Temperature: 0.2,
		Messages:    messages,
	}

	resp, err := client.CreateChatCompletion(ctx, req)
	if err != nil {
		return "", err
	}

	content := array.Reduce(
		resp.Choices,
		func(carry string, item openai.ChatCompletionChoice) string {
			return carry + "\n" + item.Message.Content
		},
		"",
	)

	return content, nil
}
