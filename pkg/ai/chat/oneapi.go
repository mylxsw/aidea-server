package chat

import (
	"context"
	"strings"

	"github.com/mylxsw/aidea-server/pkg/ai/oneapi"
	"github.com/sashabaranov/go-openai"
)

type OneAPIChat struct {
	oai *oneapi.OneAPI
}

func NewOneAPIChat(oai *oneapi.OneAPI) *OneAPIChat {
	return &OneAPIChat{oai: oai}
}

func (chat *OneAPIChat) initRequest(req Request) openai.ChatCompletionRequest {
	req.Model = strings.TrimPrefix(req.Model, "oneapi:")
	return completionRequest(req)
}

func (chat *OneAPIChat) Chat(ctx context.Context, req Request) (*Response, error) {
	return complete(ctx, chat.initRequest(req), chat.oai.Chat)
}

func (chat *OneAPIChat) ChatStream(ctx context.Context, req Request) (<-chan Response, error) {
	req.Stream = true
	return completeStream(ctx, chat.initRequest(req), req.reasoningMode(legacyText), chat.oai.ChatStream)
}

func (chat *OneAPIChat) MaxContextLength(model string) int {
	switch model {
	case "chatglm_turbo": // 32K
		return 32000
	}

	return 8000
}
