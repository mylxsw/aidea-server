package chat

import (
	"errors"
	"fmt"
	"github.com/mylxsw/go-utils/array"
	"github.com/pkoukk/tiktoken-go"
	"strings"
)

// ReduceMessageContextUpToContextWindow 减少对话上下文到指定的上下文窗口大小
func ReduceMessageContextUpToContextWindow(messages Messages, maxContext int) Messages {
	// Keep the active user turn intact even if it spans several tool rounds.
	if messages.hasTools() {
		for i := len(messages) - 1; i >= 0; i-- {
			if messages[i].Role == "user" {
				if maxContext <= 0 {
					return messages[i:]
				}
				maxContext--
			}
		}
		return messages
	}
	// q+a q+a ... q+a q
	// max = 2 , total = 3 => total[total - max:]
	if len(messages)-1 > maxContext*2 {
		messages = messages[len(messages)-maxContext*2-1:]
	}

	return messages
}

// ReduceMessageContext 递归减少对话上下文
func ReduceMessageContext(messages Messages, model string, maxTokens int) (reducedMessages Messages, tokenCount int, err error) {
	if messages.hasTools() {
		if err := (Request{Messages: messages}).ValidateTools(); err != nil {
			return nil, 0, err
		}
		// Only discard complete older turns. Reject an oversized active turn.
		for {
			if len(messages) == 0 || messages[0].Role == "tool" {
				return nil, 0, ErrContextExceedLimit
			}
			num, err := MessageTokenCount(messages, model)
			if err != nil || num <= maxTokens {
				return messages, num, err
			}
			messages = messages[1:]
			for len(messages) > 0 && messages[0].Role != "user" {
				messages = messages[1:]
			}
		}
	}
	num, err := MessageTokenCount(messages, model)
	if err != nil {
		return nil, 0, fmt.Errorf("MessageTokenCount: %v", err)
	}

	if num <= maxTokens {
		// 第一个消息应该是 user 消息
		if len(messages) > 1 && messages[0].Role == "assistant" {
			return messages[1:], num, nil
		}

		return messages, num, nil
	}

	if len(messages) <= 1 {
		return nil, 0, errors.New("对话上下文过长，无法继续生成")
	}

	return ReduceMessageContext(messages[1:], model, maxTokens)
}

// TextTokenCount 计算文本的 token 数量
func TextTokenCount(text string, model string) (numTokens int, err error) {
	messages := make(Messages, 0)
	messages = append(messages, Message{Content: text, Role: "system"})

	return MessageTokenCount(messages, model)
}

// MessageTokenCount 计算对话上下文的 token 数量
// TODO 不通厂商模型的 Token 计算方式可能不同，需要根据厂商模型进行区分
func MessageTokenCount(messages Messages, model string) (numTokens int, err error) {
	_model := model

	// 所有非 gpt-3.5-turbo/gpt-4 的模型，都按照 gpt-3.5 的方式处理
	if !array.In(_model, []string{"gpt-3.5-turbo", "gpt-4"}) {
		_model = "gpt-3.5-turbo"
	}

	tkm, err := tiktoken.EncodingForModel(_model)
	if err != nil {
		return 0, fmt.Errorf("EncodingForModel: %v", err)
	}

	var tokensPerMessage int
	if strings.HasPrefix(_model, "gpt-3.5-turbo") {
		tokensPerMessage = 4
	} else if strings.HasPrefix(_model, "gpt-4") {
		tokensPerMessage = 3
	} else {
		tokensPerMessage = 3
	}

	for _, message := range messages {
		numTokens += tokensPerMessage
		if extra := message.toolContext(); extra != "" {
			numTokens += len(tkm.Encode(extra, nil, nil))
		}
		if len(message.MultipartContents) > 0 {
			for _, content := range message.MultipartContents {
				if content.Type == "image_url" {
					// 智谱的 GLM 4V 模型，图片的 token 计算方式不同
					if model == "glm-4v" {
						numTokens += 1047
					} else if strings.HasPrefix(model, "claude-") {
						// Anthropic 的 claude 系列模型，图片的 token 计算方式不同，这里简单处理
						// tokens = (width px * height px)/750
						// https://docs.anthropic.com/claude/docs/vision#image-costs
						numTokens += 1000
					} else {
						if content.ImageURL != nil && content.ImageURL.Detail == "low" {
							numTokens += 65
						} else {
							// TODO 【价格昂贵，尽量避免】这里可能为 high 或者 auto，简单起见，auto 按照 high 处理
							// 简单起见，这里假设 high 时大图为 2048x2048，切割为 16 个小图
							//
							// high will enable “high res” mode, which first allows the _model to see the low res image
							// and then creates detailed crops of input images as 512px squares based on the input image size.
							// Each of the detailed crops uses twice the token budget (65 tokens) for a total of 129 tokens
							numTokens += 129 * 16
						}
					}

				} else {
					numTokens += len(tkm.Encode(content.Text, nil, nil))
				}
			}
		} else {
			numTokens += len(tkm.Encode(message.Content, nil, nil))
		}
		numTokens += len(tkm.Encode(message.Role, nil, nil))
	}
	numTokens += 3
	return numTokens, nil
}
