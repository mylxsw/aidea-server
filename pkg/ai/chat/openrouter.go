package chat

import (
	"context"
	"fmt"
	"strings"

	"github.com/mylxsw/aidea-server/pkg/ai/openrouter"
	"github.com/mylxsw/go-utils/ternary"
	"github.com/sashabaranov/go-openai"
)

type OpenRouterChat struct {
	oai *openrouter.OpenRouter
}

func NewOpenRouterChat(oai *openrouter.OpenRouter) *OpenRouterChat {
	return &OpenRouterChat{oai: oai}
}

func (chat *OpenRouterChat) initRequest(req Request) openai.ChatCompletionRequest {
	req.Model = strings.TrimPrefix(req.Model, "openrouter:")
	newReq := completionRequest(req)
	if req.EnableSearch() {
		// Doc: https://openrouter.ai/docs/features/web-search
		newReq.Model = fmt.Sprintf("%s:online", newReq.Model)
		newReq.Plugins = []map[string]any{{
			"id":          "web",
			"max_results": ternary.If(req.SearchCount > 0, req.SearchCount, 3),
		}}
	}

	return newReq
}

func (chat *OpenRouterChat) Chat(ctx context.Context, req Request) (*Response, error) {
	return complete(ctx, chat.initRequest(req), chat.oai.Chat)
}

func (chat *OpenRouterChat) ChatStream(ctx context.Context, req Request) (<-chan Response, error) {
	req.Stream = true
	return completeStream(ctx, chat.initRequest(req), req.reasoningMode(legacyRouter), chat.oai.ChatStream)
}

func (chat *OpenRouterChat) MaxContextLength(model string) int {
	return 4000
}
