package chat

import (
	"context"
	"strings"

	"github.com/mylxsw/aidea-server/pkg/ai/deepseek"
	"github.com/sashabaranov/go-openai"
)

type DeepSeekChat struct {
	oai *deepseek.DeepSeek
}

func NewDeepSeekChat(oai *deepseek.DeepSeek) *DeepSeekChat {
	return &DeepSeekChat{oai: oai}
}

func (chat *DeepSeekChat) initRequest(req Request) openai.ChatCompletionRequest {
	req.Model = strings.TrimPrefix(req.Model, "deepseek:")
	if !req.OpenAIProtocol && !req.AgentRequest() && req.EnableReasoning() && !strings.Contains(req.GetSystemPrompt(), "<think>") {
		req = *req.MergeSystemPrompt("In every output, response using the following format:\n<think>\n{reasoning_content}\n</think>\n\n{content}")
	}

	return completionRequest(req)
}

func (chat *DeepSeekChat) Chat(ctx context.Context, req Request) (*Response, error) {
	return complete(ctx, chat.initRequest(req), chat.oai.Chat)
}

func (chat *DeepSeekChat) ChatStream(ctx context.Context, req Request) (<-chan Response, error) {
	req.Stream = true
	return completeStream(ctx, chat.initRequest(req), req.reasoningMode(legacyDeepSeek), chat.oai.ChatStream)
}

func (chat *DeepSeekChat) MaxContextLength(model string) int {
	return 4000
}
