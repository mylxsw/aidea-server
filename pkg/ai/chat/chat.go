package chat

import (
	"context"
	"errors"

	"github.com/mylxsw/aidea-server/pkg/ai/anthropic"
	"github.com/mylxsw/aidea-server/pkg/ai/deepseek"
	"github.com/mylxsw/aidea-server/pkg/ai/google"
	"github.com/mylxsw/aidea-server/pkg/ai/oneapi"
	"github.com/mylxsw/aidea-server/pkg/ai/openai"
	"github.com/mylxsw/aidea-server/pkg/ai/openrouter"
	"github.com/mylxsw/aidea-server/pkg/misc"
	"github.com/mylxsw/aidea-server/pkg/proxy"
	"github.com/mylxsw/aidea-server/pkg/repo"
	"github.com/mylxsw/aidea-server/pkg/repo/model"
	"github.com/mylxsw/aidea-server/pkg/search"
	"github.com/mylxsw/aidea-server/pkg/service"
	"github.com/mylxsw/aidea-server/pkg/youdao"
	"github.com/mylxsw/asteria/log"
	"github.com/mylxsw/glacier/infra"
	"github.com/mylxsw/go-utils/ternary"
	"net/http"
	"strings"

	"github.com/mylxsw/aidea-server/config"
	"github.com/mylxsw/go-utils/array"
)

var (
	ErrContextExceedLimit = errors.New("上下文长度超过最大限制")
	ErrContentFilter      = errors.New("请求或响应内容包含敏感词")
)

type Message struct {
	ToolCalls         []ToolCall          `json:"tool_calls,omitempty"`
	ToolCallID        string              `json:"tool_call_id,omitempty"`
	Name              string              `json:"name,omitempty"`
	ReasoningContent  string              `json:"reasoning_content,omitempty"`
	Role              string              `json:"role"`
	Content           string              `json:"content"`
	MultipartContents []*MultipartContent `json:"multipart_content,omitempty"`
}

func (m Message) UploadedFile() *FileURL {
	mc := array.Filter(m.MultipartContents, func(part *MultipartContent, _ int) bool {
		return part.Type == "file" && part.FileURL != nil && part.FileURL.URL != ""
	})

	if len(mc) == 0 {
		return nil
	}

	return mc[0].FileURL
}

type MultipartContent struct {
	// Type 对于 OpenAI 来说， type 可选值为 image_url/text
	Type     string    `json:"type"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
	Text     string    `json:"text,omitempty"`
	FileURL  *FileURL  `json:"file_url,omitempty"`
}

type FileURL struct {
	// URL is the URL of the file
	URL string `json:"url,omitempty"`
	// Name is the name of the file
	Name string `json:"name,omitempty"`
}

type ImageURL struct {
	// URL Either a URL of the image or the base64 encoded image data.
	URL string `json:"url,omitempty"`
	// Detail Specifies the detail level of the image
	// Three options, low, high, or auto, you have control over how the model processes the image and generates its textual understanding.
	// By default, the model will use the auto setting which will look at the image input size and decide if it should use the low or high setting
	//
	// - `low` will disable the “high res” model. The model will receive a low-res 512px x 512px version of the image,
	//   and represent the image with a budget of 65 tokens. This allows the API to return faster responses and consume
	//   fewer input tokens for use cases that do not require high detail.
	//
	// - `high` will enable “high res” mode, which first allows the model to see the low res image and
	//   then creates detailed crops of input images as 512px squares based on the input image size.
	//   Each of the detailed crops uses twice the token budget (65 tokens) for a total of 129 tokens.
	Detail string `json:"detail,omitempty"`
}

type Messages []Message

// Purification Filter out unsupported message types (file document upload), currently only support text and image_url.
func (ms Messages) Purification() Messages {
	return array.Map(ms, func(item Message, _ int) Message {
		if len(item.MultipartContents) <= 0 {
			return item
		}

		mul := make([]*MultipartContent, 0)
		for _, content := range item.MultipartContents {
			if array.In(content.Type, []string{"image_url", "text"}) {
				mul = append(mul, content)
				continue
			}
		}

		item.MultipartContents = mul
		return item
	})
}

func (ms Messages) ToLogEntry() Messages {
	ret := make(Messages, len(ms))
	for i, msg := range ms {
		mm := Message{
			Role:       msg.Role,
			Content:    misc.ReduceString(msg.Content, 200),
			Name:       misc.ReduceString(msg.Name, 100),
			ToolCallID: misc.ReduceString(nativeID(msg.ToolCallID), 100),
		}
		if msg.Role == "tool" {
			mm.Content = "[tool result]"
		}
		for _, call := range msg.ToolCalls {
			call.ID = misc.ReduceString(nativeID(call.ID), 100)
			call.Function.Name = misc.ReduceString(call.Function.Name, 100)
			call.Function.Arguments = ""
			mm.ToolCalls = append(mm.ToolCalls, call)
		}

		if msg.Role != "tool" && msg.MultipartContents != nil {
			mm.MultipartContents = make([]*MultipartContent, len(msg.MultipartContents))
			for j, part := range msg.MultipartContents {
				mm.MultipartContents[j] = &MultipartContent{
					Type: part.Type,
					Text: misc.ReduceString(part.Text, 200),
				}

				if part.ImageURL != nil {
					mm.MultipartContents[j].ImageURL = &ImageURL{
						URL:    misc.ReduceString(part.ImageURL.URL, 200),
						Detail: part.ImageURL.Detail,
					}
				}
			}
		}

		ret[i] = mm
	}

	return ret
}

func (ms Messages) HasImage() bool {
	for _, msg := range ms {
		for _, part := range msg.MultipartContents {
			if part.ImageURL != nil && part.ImageURL.URL != "" {
				return true
			}
		}
	}

	return false
}

// Fix 模型上下文预处理：
// 1. 强制上下文为 user/assistant 轮流出现
// 2. 第一个普通消息必须是用户消息
// 3. 最后一条消息必须是用户消息
func (ms Messages) Fix() Messages {
	// Tool calls and parallel results form an ordered exchange, not alternating text.
	if len(ms) == 0 || ms.hasTools() {
		return ms
	}
	msgs := ms
	// 如果最后一条消息不是用户消息，则补充一条用户消息
	last := msgs[len(msgs)-1]
	if last.Role != "user" {
		last = Message{
			Role:    "user",
			Content: "继续",
		}
		msgs = append(msgs, last)
	}

	// 过滤掉 system 消息，因为 system 消息需要在每次对话中保留，不受上下文长度限制
	systemMsgs := array.Filter(msgs, func(m Message, _ int) bool { return m.Role == "system" })
	if len(systemMsgs) > 0 {
		msgs = array.Filter(msgs, func(m Message, _ int) bool { return m.Role != "system" })
	}

	finalMessages := make([]Message, 0)
	var lastRole string
	var lastContent string

	for _, m := range array.Reverse(msgs) {
		if m.Role == lastRole && m.Content == lastContent {
			continue
		}

		if m.Role == lastRole {
			complementaryRole := ternary.If(m.Role == "assistant", "user", "assistant")
			finalMessages = append(finalMessages, Message{
				Role:    complementaryRole,
				Content: ternary.If(complementaryRole == "user", "继续", "嗯，我需要一点时间来思考一下"),
			})
		}

		lastRole = m.Role
		lastContent = m.Content
		finalMessages = append(finalMessages, m)
	}

	if len(finalMessages)%2 == 0 {
		finalMessages = finalMessages[:len(finalMessages)-1]
	}

	return append(systemMsgs, array.Reverse(finalMessages)...)
}

// Request represents a request structure for chat completion API.
type Request struct {
	replay            replayScope
	restored          map[string]nativeReplay
	Tools             []Tool         `json:"tools,omitempty"`
	ToolChoice        any            `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool          `json:"parallel_tool_calls,omitempty"`
	ReasoningEffort   string         `json:"reasoning_effort,omitempty"`
	StreamOptions     *StreamOptions `json:"stream_options,omitempty"`
	StreamSpecified   bool           `json:"-"`
	OpenAIProtocol    bool           `json:"-"`
	Stream            bool           `json:"stream,omitempty"`
	Model             string         `json:"model"`
	Messages          Messages       `json:"messages"`
	MaxTokens         int            `json:"max_tokens,omitempty"`
	N                 int            `json:"n,omitempty"` // 复用作为 room_id
	HistoryID         int            `json:"history_id,omitempty"`
	Temperature       float64        `json:"temperature,omitempty"`

	// 业务定制字段
	RoomID    int64 `json:"-"`
	WebSocket bool  `json:"-"`

	// TempModel 用户可以指定临时模型来进行当前对话，实现临时切换模型的功能
	TempModel string `json:"temp_model,omitempty"`
	// Flags 用于传递一些特殊的标记，进行更高级的控制
	Flags []string `json:"flags,omitempty"`

	// 额外参数
	SearchCount int `json:"search_count,omitempty"`
}

func (req Request) EnableReasoning() bool {
	if req.ReasoningEffort != "" {
		return req.ReasoningEffort != "off" && req.ReasoningEffort != "none"
	}
	return array.In("reasoning", req.Flags)
}

func (req Request) EnableSearch() bool {
	return req.UserTurn() && array.In("search", req.Flags)
}

func (req Request) Purification() Request {
	req.Messages = req.Messages.Purification()
	return req
}

func (req Request) Init() Request {
	// 去掉模型名称前缀
	modelSegs := strings.Split(req.Model, ":")
	if len(modelSegs) > 1 {
		modelSegs = modelSegs[1:]
	}

	req.Model = strings.Join(modelSegs, ":")

	// 获取 room id
	// 这里复用了参数 N
	req.RoomID = int64(req.N)
	if req.N != 0 {
		req.N = 0
	}

	// 过滤掉内容为空的 message
	req.Messages = array.Filter(req.Messages, func(item Message, _ int) bool {
		return strings.TrimSpace(item.Content) != "" || len(item.MultipartContents) > 0 || item.Role == "tool" || len(item.ToolCalls) > 0
	})

	// TODO 临时方案，对于 Google Gemini Pro Vision 模型，有以下特性:
	// 1. 不支持多轮对话
	// 2. 请求中必须包含图片
	if req.Model == google.ModelGeminiProVision && !req.Messages.hasTools() && len(req.Messages) > 1 {
		// 只保留最后一条消息
		req.Messages = req.Messages[len(req.Messages)-1:]
	}

	return req
}

// ReplaceSystemPrompt 替换系统提示消息
func (req Request) ReplaceSystemPrompt(prompt string) *Request {
	if len(req.Messages) > 0 && req.Messages[0].Role == "system" {
		req.Messages[0].Content = prompt
	} else {
		req.Messages = append(Messages{{Role: "system", Content: prompt}}, req.Messages...)
	}

	return &req
}

// GetSystemPrompt 获取系统提示消息
func (req Request) GetSystemPrompt() string {
	if len(req.Messages) > 0 && req.Messages[0].Role == "system" {
		return req.Messages[0].Content
	}

	return ""
}

// MergeSystemPrompt 合并系统提示消息
func (req Request) MergeSystemPrompt(prompt string) *Request {
	if prompt == "" {
		return &req
	}

	if len(req.Messages) > 0 && req.Messages[0].Role == "system" {
		req.Messages[0].Content = prompt + "\n" + req.Messages[0].Content
	} else {
		req.Messages = append(Messages{{Role: "system", Content: prompt}}, req.Messages...)
	}

	return &req
}

// AddContextToLastMessage 添加上下文到最后一轮对话
func (req Request) AddContextToLastMessage(context string) *Request {
	if req.UserTurn() {
		req.Messages[len(req.Messages)-1].Content = context + "\n" + req.Messages[len(req.Messages)-1].Content
	}

	return &req
}

// FixContextWindow 修复请求内容，注意：上下文长度修复后，最终的上下文数量不包含 system 消息和用户最后一条消息
func (req Request) FixContextWindow(chat Chat, maxContextMessageCount int64, maxTokenCount int, maxTokenPerMessage int) (*Request, int64, error) {
	// 自动缩减上下文长度至满足模型要求的最大长度，尽可能避免出现超过模型上下文长度的问题
	if err := req.ValidateTools(); err != nil {
		return nil, 0, err
	}
	systemMessages := array.Filter(req.Messages, func(item Message, _ int) bool { return item.Role == "system" })
	systemMessageLen, _ := MessageTokenCount(systemMessages, req.Model)

	// 模型允许的 Tokens 数量和请求参数指定的 Tokens 数量，取最小值
	modelTokenLimit := chat.MaxContextLength(req.Model) - systemMessageLen
	if modelTokenLimit < maxTokenCount {
		maxTokenCount = modelTokenLimit
	}

	toolTokens, err := req.toolTokens()
	if err != nil {
		return nil, 0, err
	}
	messages, inputTokens, err := ReduceMessageContext(
		ReduceMessageContextUpToContextWindow(
			array.Filter(req.Messages, func(item Message, _ int) bool { return item.Role != "system" }),
			int(maxContextMessageCount),
		),
		req.Model,
		maxTokenCount-toolTokens,
	)
	if err != nil {
		return nil, 0, errors.New("超过模型最大允许的上下文长度限制，请尝试“新对话”或缩短输入内容长度")
	}

	if len(messages) > 0 {
		for _, msg := range messages {
			tks, _ := TextTokenCount(msg.textContent()+msg.toolContext(), req.Model)
			if tks > maxTokenPerMessage {
				return nil, 0, errors.New("单条消息长度超过最大限制，请缩短输入内容长度")
			}
		}
	}

	req.Messages = array.Map(append(systemMessages, messages...), func(item Message, _ int) Message {
		if len(item.MultipartContents) > 0 {
			item.MultipartContents = array.Map(item.MultipartContents, func(part *MultipartContent, _ int) *MultipartContent {
				if part.ImageURL != nil && part.ImageURL.URL != "" && part.ImageURL.Detail == "" {
					part.ImageURL.Detail = "low"
				}

				return part
			})
		}
		return item
	})

	return &req, int64(inputTokens + toolTokens), nil
}

func (req Request) ResolveCalFeeModel(conf *config.Config) string {
	return req.Model
}

type Response struct {
	PromptReported     bool       `json:"-"`
	CompletionReported bool       `json:"-"`
	StreamEnd          bool       `json:"-"`
	ToolCalls          []ToolCall `json:"tool_calls,omitempty"`
	Usage              *Usage     `json:"usage,omitempty"`
	Error              string     `json:"error,omitempty"`
	ErrorCode          string     `json:"error_code,omitempty"`
	Text               string     `json:"text,omitempty"`
	FinishReason       string     `json:"finish_reason,omitempty"`
	InputTokens        int        `json:"input_tokens,omitempty"`
	OutputTokens       int        `json:"output_tokens,omitempty"`
	ReasoningContent   string     `json:"reasoning_content,omitempty"`
}

type Chat interface {
	// Chat 以请求-响应的方式进行对话
	Chat(ctx context.Context, req Request) (*Response, error)
	// ChatStream 以流的方式进行对话
	ChatStream(ctx context.Context, req Request) (<-chan Response, error)
	// MaxContextLength 获取模型的最大上下文长度
	MaxContextLength(model string) int
}

type ChannelQuery interface {
	// Channels Get all channels for the specified model
	Channels(modelName string) []repo.ModelProvider
}

type Imp struct {
	ai       *AI
	svc      *service.Service
	proxy    *proxy.Proxy
	resolver infra.Resolver
	searcher search.Searcher
}

func NewChat(conf *config.Config, resolver infra.Resolver, svc *service.Service, ai *AI, searcher search.Searcher) Chat {
	var proxyDialer *proxy.Proxy
	if conf.SupportProxy() {
		resolver.MustResolve(func(pp *proxy.Proxy) {
			proxyDialer = pp
		})
	}

	return &Imp{ai: ai, svc: svc, proxy: proxyDialer, resolver: resolver, searcher: searcher}
}

func (ai *Imp) queryModel(modelId string) repo.Model {
	pro := ai.svc.Chat.Model(context.Background(), modelId)
	if pro == nil {
		pro = &repo.Model{
			Providers: []repo.ModelProvider{
				{Name: service.ProviderOpenAI},
			},
			Models: model.Models{
				ModelId: modelId,
			},
			Meta: repo.ModelMeta{
				Restricted: true,
				MaxContext: 4000,
			},
		}
	}

	return *pro
}

// selectImp 选择合适的 AI 服务提供商
//
// 并不是所有类型的渠道都支持动态配置（根据数据库 channels 中的配置创建客户端），目前只有 openai/oneapi/openrouter 支持
// 首先 根据 Channel ID 选择对应的 AI 服务提供商，如果 Channel ID 不存在或者对应的 AI 服务提供商不支持，则根据 Model ID 选择对应的 AI 服务提供商
// 如果 Model ID 也不存在或者对应的 AI 服务提供商不支持，则使用 OpenAI 作为默认的 AI 服务提供商
func (ai *Imp) selectImp(provider repo.ModelProvider) Chat {
	if provider.ID > 0 {
		ch, err := ai.svc.Chat.Channel(context.Background(), provider.ID)
		if err != nil {
			log.F(log.M{"provider": provider}).Errorf("get channel %d failed: %v", provider.ID, err)
		} else {
			switch ch.Type {
			case service.ProviderOpenAI:
				return ai.createOpenAIClient(ch)
			case service.ProviderOneAPI:
				return ai.createOneAPIClient(ch)
			case service.ProviderOpenRouter:
				return ai.createOpenRouterClient(ch)
			case service.ProviderDeepSeek:
				return ai.createDeepSeekClient(ch)
			case service.ProviderAnthropic:
				return ai.createAnthropicClient(ch)
			default:
				if ret := ai.selectProvider(ch.Type); ret != nil {
					return ret
				}
			}
		}
	}

	if ret := ai.selectProvider(provider.Name); ret != nil {
		return ret
	}

	log.Errorf("unsupported provider: %s, using openai instead", provider.Name)

	return ai.ai.OpenAI
}

func (ai *Imp) selectProvider(name string) Chat {
	switch name {
	case service.ProviderOpenAI:
		return ai.ai.OpenAI
	case service.ProviderXunFei:
		return ai.ai.Xfyun
	case service.ProviderWenXin:
		return ai.ai.Baidu
	case service.ProviderDashscope:
		return ai.ai.DashScope
	case service.ProviderSenseNova:
		return ai.ai.SenseNova
	case service.ProviderTencent:
		return ai.ai.Tencent
	case service.ProviderBaiChuan:
		return ai.ai.Baichuan
	case service.Provider360:
		return ai.ai.GPT360
	case service.ProviderOneAPI:
		return ai.ai.OneAPI
	case service.ProviderOpenRouter:
		return ai.ai.Openrouter
	case service.ProviderSky:
		return ai.ai.Sky
	case service.ProviderZhipu:
		return ai.ai.Zhipu
	case service.ProviderMoonshot:
		return ai.ai.Moonshot
	case service.ProviderGoogle:
		return ai.ai.Google
	case service.ProviderAnthropic:
		return ai.ai.Anthropic
	default:
	}

	return nil
}

func (ai *Imp) Chat(ctx context.Context, req Request) (*Response, error) {
	req, pro := ai.standardizedRequest(ctx, req)
	return ai.selectImp(pro).Chat(ctx, req)
}

// Channels Get all channels for the specified model
func (ai *Imp) Channels(modelName string) []repo.ModelProvider {
	return ai.queryModel(modelName).Providers
}

// standardizedRequest 标准化请求，根据请求的模型选择合适的 AI 服务提供商等
func (ai *Imp) standardizedRequest(ctx context.Context, req Request) (Request, repo.ModelProvider) {
	mod := ai.queryModel(req.Model)

	// 如果启用了 Reasoning，则优先使用 Reasoning 模型
	reasoningModels := array.Filter(mod.Providers, func(pro repo.ModelProvider, _ int) bool {
		return pro.Type == repo.ModelProviderTypeReasoning
	})
	defaultModels := array.Filter(mod.Providers, func(pro repo.ModelProvider, _ int) bool {
		return pro.Type != repo.ModelProviderTypeReasoning
	})

	if req.EnableReasoning() {
		mod.Providers = append(reasoningModels, defaultModels...)
	} else {
		mod.Providers = append(defaultModels, reasoningModels...)
	}

	pro := mod.SelectProvider(ctx)

	if pro.ModelRewrite != "" {
		req.Model = pro.ModelRewrite
	}

	req = *req.MergeSystemPrompt(mod.Meta.Prompt)
	req.Messages = req.Messages.Fix()

	if mod.Meta.Temperature > 0 {
		req.Temperature = mod.Meta.Temperature
	}

	if req.EnableSearch() {
		req.SearchCount = ternary.If(mod.Meta.SearchCount > 0, mod.Meta.SearchCount, 3)
	}

	return req, pro
}

func (ai *Imp) ChatStream(ctx context.Context, req Request) (<-chan Response, error) {
	req, pro := ai.standardizedRequest(ctx, req)
	log.F(log.M{"model": req.Model, "message": req.Messages.ToLogEntry()}).Debug("chat stream request")
	return ai.selectImp(pro).ChatStream(ctx, req)
}

func (ai *Imp) MaxContextLength(model string) int {
	mod := ai.queryModel(model)
	if mod.Meta.MaxContext > 0 {
		return mod.Meta.MaxContext
	}

	ret := ai.selectImp(mod.SelectProvider(context.Background())).MaxContextLength(model)
	if ret > 0 {
		return ret
	}

	return 4000
}

// createOpenAIClient 创建一个 OpenAI Client
func (ai *Imp) createOpenAIClient(ch *repo.Channel) Chat {
	conf := openai.Config{
		Enable:        true,
		OpenAIServers: []string{ch.Server},
		OpenAIKeys:    []string{ch.Secret},
		AutoProxy:     ch.Meta.UsingProxy,
	}

	if ch.Meta.OpenAIAzure {
		conf.OpenAIAzure = true
		conf.OpenAIAPIVersion = ch.Meta.OpenAIAzureAPIVersion
	}

	return NewOpenAIChat(openai.NewOpenAIClient(&conf, ai.proxy))
}

// createOneAPIClient 创建一个 OneAPI Client
func (ai *Imp) createOneAPIClient(ch *repo.Channel) Chat {
	conf := openai.Config{
		Enable:        true,
		OpenAIServers: []string{ch.Server},
		OpenAIKeys:    []string{ch.Secret},
		AutoProxy:     ch.Meta.UsingProxy,
	}

	var trans youdao.Translater
	_ = ai.resolver.Resolve(func(t youdao.Translater) {
		trans = t
	})

	return NewOneAPIChat(oneapi.New(openai.NewOpenAIClient(&conf, ai.proxy), trans))
}

// createOpenRouterClient 创建一个 OpenRouter Client
func (ai *Imp) createOpenRouterClient(ch *repo.Channel) Chat {
	if ch.Server == "" {
		ch.Server = "https://openrouter.ai/api/v1"
	}

	conf := openai.Config{
		Enable:        true,
		OpenAIServers: []string{ch.Server},
		OpenAIKeys:    []string{ch.Secret},
		AutoProxy:     ch.Meta.UsingProxy,
		Header: http.Header{
			"HTTP-Referer": []string{"https://web.aicode.cc"},
			"X-Title":      []string{"AIdea"},
		},
	}

	return NewOpenRouterChat(openrouter.NewOpenRouter(openai.NewOpenAIClient(&conf, ai.proxy)))
}

// createDeepSeekClient 创建一个 DeepSeek Client
func (ai *Imp) createDeepSeekClient(ch *repo.Channel) Chat {
	if ch.Server == "" {
		ch.Server = "https://api.deepseek.com"
	}

	conf := openai.Config{
		Enable:        true,
		OpenAIServers: []string{ch.Server},
		OpenAIKeys:    []string{ch.Secret},
		AutoProxy:     ch.Meta.UsingProxy,
		Header: http.Header{
			"HTTP-Referer": []string{"https://web.aicode.cc"},
			"X-Title":      []string{"AIdea"},
		},
	}

	return NewDeepSeekChat(deepseek.NewDeepSeek(openai.NewOpenAIClient(&conf, ai.proxy)))
}

// createAnthropicClient 创建一个 Anthropic Client
func (ai *Imp) createAnthropicClient(ch *repo.Channel) Chat {
	if ch.Server == "" {
		ch.Server = "https://api.anthropic.com"
	}

	client := &http.Client{}
	if ch.Meta.UsingProxy && ai.proxy != nil {
		client.Transport = ai.proxy.BuildTransport()
	}

	return NewAnthropicChat(anthropic.New(ch.Server, ch.Secret, client))
}
