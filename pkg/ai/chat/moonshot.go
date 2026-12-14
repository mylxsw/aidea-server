package chat

import (
	"context"
	"strings"

	"github.com/mylxsw/aidea-server/pkg/ai/moonshot"
	oai "github.com/mylxsw/aidea-server/pkg/ai/openai"
	"github.com/sashabaranov/go-openai"
)

type MoonshotChat struct {
	oai *moonshot.Moonshot
}

func NewMoonshotChat(oai *moonshot.Moonshot) *MoonshotChat {
	return &MoonshotChat{oai: oai}
}

func (chat *MoonshotChat) initRequest(req Request) (*openai.ChatCompletionRequest, error) {
	req.Model = strings.TrimPrefix(req.Model, "moonshot:")

	if req.AgentRequest() || req.OpenAIProtocol {
		r := completionRequest(req)
		return &r, nil
	}
	var systemMessages []openai.ChatCompletionMessage
	var contextMessages []openai.ChatCompletionMessage

	for _, msg := range req.Messages {
		m := openai.ChatCompletionMessage{
			Role:    msg.Role,
			Content: msg.Content,
		}

		if msg.Role == "system" {
			systemMessages = append(systemMessages, m)
		} else {
			contextMessages = append(contextMessages, m)
		}
	}

	msgs, tokenCount, err := oai.ReduceChatCompletionMessages(
		contextMessages,
		req.Model,
		oai.ModelMaxContextSize(req.Model),
	)
	if err != nil {
		return nil, err
	}

	messages := append(systemMessages, msgs...)
	req.Model = oai.SelectBestModel(req.Model, tokenCount)

	return &openai.ChatCompletionRequest{
		Model:     req.Model,
		Messages:  messages,
		MaxTokens: req.MaxTokens,
	}, nil
}

func (chat *MoonshotChat) Chat(ctx context.Context, req Request) (*Response, error) {
	r, err := chat.initRequest(req)
	if err != nil {
		return nil, err
	}
	return complete(ctx, *r, chat.oai.Chat)
}

func (chat *MoonshotChat) ChatStream(ctx context.Context, req Request) (<-chan Response, error) {
	req.Stream = true
	r, err := chat.initRequest(req)
	if err != nil {
		return nil, err
	}
	return completeStream(ctx, *r, req.reasoningMode(legacyText), chat.oai.ChatStream)
}

func (chat *MoonshotChat) MaxContextLength(model string) int {
	switch model {
	case moonshot.ModelMoonshotV1_8K: // 32K
		return 7000
	case moonshot.ModelMoonshotV1_32K:
		return 30000
	case moonshot.ModelMoonshotV1_128K:
		return 120000
	}

	return 7000
}
