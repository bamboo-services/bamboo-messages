package completions

import (
	"net/http"

	"github.com/bamboo-services/bamboo-messages/provider"
)

// CompletionsProvider OpenAI Chat Completions 协议适配器实现。
//
// 在去 SDK 化重构后，不再嵌入 openai-go Client，
// 而是统一持有 *provider.HTTPClient 进行 HTTP 通信。
// legacyCompat 标志控制旧版端点兼容行为。
type CompletionsProvider struct {
	httpClient     *provider.HTTPClient
	legacyCompat   bool
	includeUsage   bool
	degradedReason provider.DegradedReasonStrategy
	legacyCacheKey bool
	stripThinkTags bool
}

// ============================================
// Options 模式 — Functional Options
// ============================================

// Option 配置 CompletionsProvider 的函数选项。
//
// 通过 WithAPIKey、WithBaseURL、WithHeader 等选项函数应用配置。
type Option func(*config)

// config Provider 运行时配置。
//
// 存储 API Key、BaseURL、Headers 等配置项。
type config struct {
	apiKey         string
	baseURL        string
	headers        map[string]string
	legacyCompat   bool
	includeUsage   bool
	interceptors   []provider.RequestInterceptor
	degradedReason provider.DegradedReasonStrategy
	legacyCacheKey bool
	stripThinkTags bool
	httpClient     *http.Client
}

// WithAPIKey 设置 API 密钥。
//
// 用于向 OpenAI API 进行身份验证。
func WithAPIKey(key string) Option {
	return func(c *config) { c.apiKey = key }
}

// WithBaseURL 设置自定义基础 URL
//
// 用于将请求指向非官方端点，例如：
//   - 自建 API 网关 / 代理服务
//   - Azure OpenAI、one-api、new-api 等 OpenAI 兼容服务
//   - 本地模型部署（Ollama、vLLM 等 OpenAI 兼容端点）
//
// 留空则使用 SDK 默认端点。
func WithBaseURL(url string) Option {
	return func(c *config) { c.baseURL = url }
}

// WithHeader 添加自定义 HTTP 请求头
func WithHeader(key, value string) Option {
	return func(c *config) {
		if c.headers == nil {
			c.headers = make(map[string]string)
		}
		c.headers[key] = value
	}
}

// WithLegacyCompat 启用旧版兼容模式。
//
// 开启后，CompletionsProvider 将使用旧版行为模式，
// 用于兼容早期 API 响应格式或特定第三方端点的非标准行为。
func WithLegacyCompat() Option {
	return func(c *config) { c.legacyCompat = true }
}

// WithIncludeUsage 在 legacyCompat 模式下强制发送 stream_options.include_usage=true。
//
// 部分 Legacy 端点（如 GLM Coding Plan、Kimi Coding）在不发送 stream_options 时
// 不在最终 chunk 返回 usage，导致计费数据缺失。
// 开启此选项后，即使 legacyCompat=true 也会发送 stream_options 参数。
//
// 非 legacyCompat 模式下此选项无效果（默认已发送 stream_options）。
func WithIncludeUsage(include bool) Option {
	return func(c *config) { c.includeUsage = include }
}

// WithInterceptor 注册一个请求拦截器。
//
// 多次调用按调用顺序追加。拦截器在 Provider 发起上游 HTTP 请求前执行，
// 可对已序列化的 JSON body 做任意修改（如参数覆盖、字段删除、签名注入）。
// 拦截器返回 error 时立即中止请求并向上冒泡。
func WithInterceptor(fn provider.RequestInterceptor) Option {
	return func(c *config) {
		if fn == nil {
			return
		}
		c.interceptors = append(c.interceptors, fn)
	}
}

// WithDegradedReason 设置流式中断降级时补发的完成原因策略。
//
// 默认 DegradedReasonStop（中断时返回 stop）。Agent Loop 场景启用
// DegradedReasonToolUse 后，带 tools 请求中断时返回 tool_calls，
// 让上层 agent 继续轮询而非终止。
func WithDegradedReason(strategy provider.DegradedReasonStrategy) Option {
	return func(c *config) { c.degradedReason = strategy }
}

// WithLegacyCacheKey 在 Legacy 模式下启用 prompt_cache_key 发送。
//
// 默认情况下 Legacy 模式跳过 prompt_cache_key（GLM 等端点不支持）。
// 但 Kimi (Moonshot) 等端点官方支持 prompt_cache_key，开启此选项可提升缓存命中率。
//
// 仅在 legacyCompat=true 时生效；非 Legacy 模式始终发送 prompt_cache_key。
func WithLegacyCacheKey(enabled bool) Option {
	return func(c *config) { c.legacyCacheKey = enabled }
}

// WithStripThinkTags 启用内联 think 标签剥离。
//
// 部分 OpenAI 兼容端点（DeepSeek-R1 早期格式、GLM、QwQ 及部分代理转换层）
// 将推理内容以 XML 风格标签包裹后混入 content 字段，而非使用标准的
// reasoning_content 字段。未处理时这些标签会作为正文透传到下游客户端，
// 显示为可见的字面标签文本。
//
// 开启后：
//   - 流式：content 增量经状态机扫描，配对标签之间的内容转为 thinking 事件，
//     孤立闭标签（reasoning_content 泄漏残余）被静默移除
//   - 非流式：配对标签之间的内容合并到 CompletionResult.Thinking
//
// 默认关闭。仅在确认上游端点存在内联标签行为时启用，避免改写
// 模型有意输出的标签文本。
func WithStripThinkTags() Option {
	return func(c *config) { c.stripThinkTags = true }
}

// WithHTTPClient 注入自定义 *http.Client（如动态代理或自定义 TLS 客户端）。
func WithHTTPClient(client *http.Client) Option {
	return func(c *config) { c.httpClient = client }
}

// ============================================
// 构造函数
// ============================================

const defaultBaseURL = "https://api.openai.com/v1"

// NewCompletionsProvider 创建 OpenAI Chat Completions 协议适配器实例（最简形式）。
//
// 仅指定 API Key，默认连接 SDK 默认端点。
func NewCompletionsProvider(apiKey string) *CompletionsProvider {
	return NewCompletionsProviderWithOptions(WithAPIKey(apiKey))
}

// NewCompletionsProviderWithOptions 创建 OpenAI Chat Completions 协议适配器实例（Options 模式）。
//
// 支持完整的配置选项，包括自定义 BaseURL、Headers 等。
// 认证使用 Authorization: Bearer 模式。
func NewCompletionsProviderWithOptions(opts ...Option) *CompletionsProvider {
	cfg := applyOptions(opts...)

	baseURL := cfg.baseURL
	if baseURL == "" {
		baseURL = defaultBaseURL
	}

	httpClient := provider.NewHTTPClient(
		baseURL,
		cfg.apiKey,
		"Authorization",
		"Bearer ",
		cfg.headers,
		cfg.interceptors,
		provider.WithHTTPClient(cfg.httpClient),
	)

	return &CompletionsProvider{
		httpClient:     httpClient,
		legacyCompat:   cfg.legacyCompat,
		includeUsage:   cfg.includeUsage,
		degradedReason: cfg.degradedReason,
		legacyCacheKey: cfg.legacyCacheKey,
		stripThinkTags: cfg.stripThinkTags,
	}
}

func applyOptions(opts ...Option) *config {
	cfg := &config{}
	for _, opt := range opts {
		opt(cfg)
	}
	return cfg
}

// GetProviderType 获取协议类型标识。
//
// 返回 provider.ProviderOpenAICompletions 常量，标识当前使用的协议类型。
func (p *CompletionsProvider) GetProviderType() provider.ProviderType {
	return provider.ProviderOpenAICompletions
}
