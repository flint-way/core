package agent

import (
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/flint-way/core/provider"
	"github.com/flint-way/core/store"
	"github.com/flint-way/core/tool"
)

// Config 定义 Agent 的强类型显式配置（默认不隐式读取环境变量）。
type Config struct {
	WorkDir             string
	Model               string
	AvailableModels     []string
	BaseURL             string
	APIKey              string
	SystemPrompt        string
	PermissionMode      string
	MaxStep             int64
	StepExtendSize      int
	MaxHistory          int
	MaxContextTokens    int
	ModelContextWindow  int
	CompactTriggerRatio float64
	CompactTargetRatio  float64
	MaxRunDuration      time.Duration
	TokenBudget         int64
	ToolTimeout         time.Duration
	ToolMaxRetries      int
	EnableFileMentions  bool
	EnablePromptCache   bool
	PromptCacheTTL      string
	HTTPClient          *http.Client
	Providers           []provider.Provider
	Stores              store.Bundle
	// Presenter 非空时构造后自动启用 presenter 语义投影桥
	// （三端共用 TurnView/Patch/快照，见 presenter_bridge.go）。
	Presenter        *PresenterConfig
	Interaction      InteractionHandler
	Tools            []tool.Tool
	RunMiddlewares   []RunMiddleware
	ModelMiddlewares []ModelMiddleware
	ToolMiddlewares  []ToolMiddleware
	CostLimits       *CostLimits
	PricingFile      string
}

// Option 用于以声明式方式配置 Agent。
type Option func(*Config) error

func defaultConfig() Config {
	cwd, _ := os.Getwd()
	return Config{
		WorkDir:        cwd,
		MaxStep:        0, // 默认不限步数，由 Doom Loop 熔断、MaxRunDuration 与 TokenBudget 兜底
		StepExtendSize: 20,
		// 条数与 Token 预算默认不写死：MaxHistory=0 不限条数，
		// MaxContextTokens=0 按模型窗口动态算水位（触发 70% / 目标 30%），
		// 避免大窗口模型被 24k/20 条过早压缩打碎 Prompt Cache 前缀。
		MaxHistory:          0,
		MaxContextTokens:    0,
		CompactTriggerRatio: 0.70,
		CompactTargetRatio:  0.30,
		PromptCacheTTL:      "1h",
		MaxRunDuration:      10 * time.Minute,
		ToolTimeout:         60 * time.Second,
		ToolMaxRetries:      1,
		PermissionMode:      PermissionAsk,
		EnableFileMentions:  true,
		HTTPClient: &http.Client{
			Timeout: 120 * time.Second,
		},
	}
}

// New 使用强类型 Option 构建器创建 Agent（默认零环境变量隐式依赖）。
func New(opts ...Option) (*Agent, error) {
	cfg := defaultConfig()
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(&cfg); err != nil {
			return nil, err
		}
	}
	if cfg.SystemPrompt == "" {
		cfg.SystemPrompt = ComposeSystemPrompt(cfg.WorkDir)
	}
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	availableModels := cfg.AvailableModels
	if len(availableModels) == 0 && cfg.Model != "" {
		availableModels = []string{cfg.Model}
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 120 * time.Second}
	}

	ag := &Agent{
		SystemPrompt:        cfg.SystemPrompt,
		Model:               cfg.Model,
		AvailableModels:     availableModels,
		ApiKey:              cfg.APIKey,
		BaseUrl:             baseURL,
		defaultBaseURL:      baseURL,
		defaultAPIKey:       cfg.APIKey,
		modelEndpoints:      make(map[string]ModelEndpoint),
		MaxStep:             cfg.MaxStep,
		StepExtendSize:      cfg.StepExtendSize,
		MaxHistory:          cfg.MaxHistory,
		MaxContextTokens:    cfg.MaxContextTokens,
		ModelContextWindow:  cfg.ModelContextWindow,
		CompactTriggerRatio: cfg.CompactTriggerRatio,
		CompactTargetRatio:  cfg.CompactTargetRatio,
		WorkDir:             cfg.WorkDir,
		EnableFileMentions:  cfg.EnableFileMentions,
		EnablePromptCache:   cfg.EnablePromptCache,
		PromptCacheTTL:      cfg.PromptCacheTTL,
		TokenBudget:         cfg.TokenBudget,
		ToolTimeout:         cfg.ToolTimeout,
		MaxRunDuration:      cfg.MaxRunDuration,
		ToolMaxRetries:      cfg.ToolMaxRetries,
		PermissionMode:      cfg.PermissionMode,
		runMode:             ModeExecute,
		sessionAllowed:      make(map[string]bool),
		Messages: []Message{
			{
				Role:    "system",
				Message: cfg.SystemPrompt,
			},
		},
		Client:           httpClient,
		registry:         tool.NewToolRegistry(),
		EnableMemory:     false,
		Metrics:          NewMetrics(),
		Checkpoints:      NewCheckpointManager(defaultMaxCheckpoints),
		ToolCache:        NewToolCache(defaultToolCacheTTL, defaultToolCacheMaxEntries),
		DryRun:           NewDryRunManager(),
		Events:           NewEventBus(),
		providers:        provider.NewRegistry(),
		stores:           cfg.Stores,
		interaction:      cfg.Interaction,
		runMiddlewares:   append([]RunMiddleware(nil), cfg.RunMiddlewares...),
		modelMiddlewares: append([]ModelMiddleware(nil), cfg.ModelMiddlewares...),
		toolMiddlewares:  append([]ToolMiddleware(nil), cfg.ToolMiddlewares...),
		pausedRuns:       make(map[string]bool),
	}
	ag.Tasks = ag.initTaskManager()

	if cfg.CostLimits != nil {
		tracker := NewCostTracker(*cfg.CostLimits)
		if p, err := LoadPricing(cfg.PricingFile); err == nil {
			tracker.SetPricer(p)
		}
		ag.Cost = tracker
	}

	for _, p := range cfg.Providers {
		ag.providers.Register(p)
	}
	for _, t := range cfg.Tools {
		if t == nil {
			continue
		}
		if err := ag.registry.Register(t); err != nil {
			return nil, fmt.Errorf("register tool %s: %w", t.Definition().Name, err)
		}
	}
	if cfg.Presenter != nil {
		ag.EnablePresenter(*cfg.Presenter)
	}
	return ag, nil
}

// WithWorkDir 设置工作目录。
func WithWorkDir(dir string) Option {
	return func(c *Config) error {
		c.WorkDir = dir
		return nil
	}
}

// WithModel 设置主模型名称。
func WithModel(model string) Option {
	return func(c *Config) error {
		c.Model = strings.TrimSpace(model)
		return nil
	}
}

// WithAvailableModels 设置可用模型列表。
func WithAvailableModels(models ...string) Option {
	return func(c *Config) error {
		c.AvailableModels = append([]string(nil), models...)
		return nil
	}
}

// WithEndpoint 设置默认模型服务端点与 API Key。
func WithEndpoint(baseURL, apiKey string) Option {
	return func(c *Config) error {
		c.BaseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
		c.APIKey = apiKey
		return nil
	}
}

// WithSystemPrompt 设置系统提示词。
func WithSystemPrompt(prompt string) Option {
	return func(c *Config) error {
		c.SystemPrompt = prompt
		return nil
	}
}

// WithPermissionMode 设置风控权限模式（readonly / ask / fast / auto）。
func WithPermissionMode(mode string) Option {
	return func(c *Config) error {
		switch mode {
		case PermissionReadOnly, PermissionAsk, PermissionFast, PermissionAuto:
			c.PermissionMode = mode
			return nil
		default:
			return fmt.Errorf("invalid permission mode: %q", mode)
		}
	}
}

// WithMaxStep 设置单次运行最大步数（<=0 表示不限步数）。
func WithMaxStep(maxStep int64) Option {
	return func(c *Config) error {
		c.MaxStep = maxStep
		return nil
	}
}

// WithMaxRunDuration 设置单次 Run 最大总时长（<=0 表示不限）。
func WithMaxRunDuration(d time.Duration) Option {
	return func(c *Config) error {
		c.MaxRunDuration = d
		return nil
	}
}

// WithTokenBudget 设置单会话 Token 预算（<=0 表示不限）。
func WithTokenBudget(budget int64) Option {
	return func(c *Config) error {
		if budget < 0 {
			budget = 0
		}
		c.TokenBudget = budget
		return nil
	}
}

// WithPromptCache 开关系统消息 Prompt Cache 断点标记。
func WithPromptCache(enabled bool) Option {
	return func(c *Config) error {
		c.EnablePromptCache = enabled
		return nil
	}
}

// WithPromptCacheTTL 设置 Prompt Cache 断点 TTL（"1h" 默认 / "5m" 厂商默认短 TTL）。
func WithPromptCacheTTL(ttl string) Option {
	return func(c *Config) error {
		switch strings.TrimSpace(ttl) {
		case "", "5m", "1h":
			c.PromptCacheTTL = strings.TrimSpace(ttl)
			return nil
		default:
			return fmt.Errorf("invalid prompt cache ttl: %q (want 5m or 1h)", ttl)
		}
	}
}

// WithMaxContextTokens 显式设置攒批压缩触发水位（Token），优先于按模型窗口动态计算；
// <=0 恢复动态计算。目标水位按 CompactTarget/Trigger 比例折算。
func WithMaxContextTokens(tokens int) Option {
	return func(c *Config) error {
		if tokens < 0 {
			tokens = 0
		}
		c.MaxContextTokens = tokens
		return nil
	}
}

// WithMaxHistory 设置历史条数硬上限（<=0 不限条数，由 Token 水位线治理）。
func WithMaxHistory(n int) Option {
	return func(c *Config) error {
		if n < 0 {
			n = 0
		}
		c.MaxHistory = n
		return nil
	}
}

// WithModelContextWindow 显式声明模型上下文窗口（Token），覆盖内置模型族表；
// 仅在未显式设置 MaxContextTokens 时参与水位计算。
func WithModelContextWindow(tokens int) Option {
	return func(c *Config) error {
		if tokens < 0 {
			tokens = 0
		}
		c.ModelContextWindow = tokens
		return nil
	}
}

// WithCompactionWaterlines 设置攒批压缩触发/目标水位比例（占模型窗口，
// 默认 0.70 / 0.30；须满足 0 < target < trigger <= 1）。
func WithCompactionWaterlines(triggerRatio, targetRatio float64) Option {
	return func(c *Config) error {
		if triggerRatio <= 0 || triggerRatio > 1 || targetRatio <= 0 || targetRatio >= triggerRatio {
			return fmt.Errorf("invalid compaction waterlines: trigger=%v target=%v", triggerRatio, targetRatio)
		}
		c.CompactTriggerRatio = triggerRatio
		c.CompactTargetRatio = targetRatio
		return nil
	}
}

// WithStores 注入领域持久化存储束（如 sqlite.Store.Bundle() 或 mem.NewBundle()）。
func WithStores(bundle store.Bundle) Option {
	return func(c *Config) error {
		c.Stores = bundle
		return nil
	}
}

// WithPresenter 启用 presenter 语义投影产生端：离散 agent
// 事件归约成三端共用 TurnView/Patch，轮次结束快照落盘
// （Store 缺省取 Stores.Presenter）。不设置则零行为变化。
func WithPresenter(cfg PresenterConfig) Option {
	return func(c *Config) error {
		cp := cfg
		c.Presenter = &cp
		return nil
	}
}

// WithProviders 注册原生多厂商模型驱动（OpenAI / Anthropic / Gemini）。
func WithProviders(providers ...provider.Provider) Option {
	return func(c *Config) error {
		c.Providers = append(c.Providers, providers...)
		return nil
	}
}

// WithInteraction 注入并发安全的宿主交互处理器。
func WithInteraction(h InteractionHandler) Option {
	return func(c *Config) error {
		c.Interaction = h
		return nil
	}
}

// WithTools 批量注册工具。
func WithTools(tools ...tool.Tool) Option {
	return func(c *Config) error {
		c.Tools = append(c.Tools, tools...)
		return nil
	}
}

// WithRunMiddleware 追加 Run 层拦截中间件。
func WithRunMiddleware(mws ...RunMiddleware) Option {
	return func(c *Config) error {
		c.RunMiddlewares = append(c.RunMiddlewares, mws...)
		return nil
	}
}

// WithModelMiddleware 追加 Model 层拦截中间件。
func WithModelMiddleware(mws ...ModelMiddleware) Option {
	return func(c *Config) error {
		c.ModelMiddlewares = append(c.ModelMiddlewares, mws...)
		return nil
	}
}

// WithToolMiddleware 追加 Tool 层拦截中间件。
func WithToolMiddleware(mws ...ToolMiddleware) Option {
	return func(c *Config) error {
		c.ToolMiddlewares = append(c.ToolMiddlewares, mws...)
		return nil
	}
}

// WithHTTPClient 注入自定义 HTTP 客户端。
func WithHTTPClient(client *http.Client) Option {
	return func(c *Config) error {
		c.HTTPClient = client
		return nil
	}
}

// WithCostLimits 启用并配置美元成本三闸门。
func WithCostLimits(limits CostLimits, pricingFile string) Option {
	return func(c *Config) error {
		cp := limits
		c.CostLimits = &cp
		c.PricingFile = pricingFile
		return nil
	}
}

// WithEnv 显式从进程环境变量加载配置（MODEL/MODELS/API_KEY/BASE_URL/MAX_STEP/MAX_RUN_DURATION/SYSTEM_PROMPT/TOKEN_BUDGET/ENABLE_PROMPT_CACHE/COST_*）。
func WithEnv() Option {
	return func(c *Config) error {
		if maxStep, err := strconv.ParseInt(strings.TrimSpace(os.Getenv("MAX_STEP")), 10, 64); err == nil && maxStep > 0 {
			c.MaxStep = maxStep
		}
		if rawDur := strings.TrimSpace(os.Getenv("MAX_RUN_DURATION")); rawDur != "" {
			if rawDur == "0" {
				c.MaxRunDuration = 0
			} else if d, dErr := time.ParseDuration(rawDur); dErr == nil && d >= 0 {
				c.MaxRunDuration = d
			}
		}
		if sp := os.Getenv("SYSTEM_PROMPT"); sp != "" {
			c.SystemPrompt = sp
		}
		model, models := parseAvailableModels(os.Getenv("MODEL"), os.Getenv("MODELS"))
		if model != "" {
			c.Model = model
		}
		if len(models) > 0 {
			c.AvailableModels = models
		}
		if baseURL := strings.TrimRight(os.Getenv("BASE_URL"), "/"); baseURL != "" {
			c.BaseURL = baseURL
		}
		if apiKey := os.Getenv("API_KEY"); apiKey != "" {
			c.APIKey = apiKey
		}
		if tb, err := strconv.ParseInt(os.Getenv("TOKEN_BUDGET"), 10, 64); err == nil && tb > 0 {
			c.TokenBudget = tb
		}
		if os.Getenv("ENABLE_PROMPT_CACHE") == "1" {
			c.EnablePromptCache = true
		}
		if ttl := strings.TrimSpace(os.Getenv("PROMPT_CACHE_TTL")); ttl == "5m" || ttl == "1h" {
			c.PromptCacheTTL = ttl
		}
		costLimits := CostLimits{
			SoftLimitUSD: parseEnvFloat("COST_SOFT_LIMIT_USD"),
			HardLimitUSD: parseEnvFloat("COST_HARD_LIMIT_USD"),
			PerRunUSD:    parseEnvFloat("COST_PER_RUN_USD"),
		}
		if os.Getenv("COST_TRACKING") == "1" || costLimits.SoftLimitUSD > 0 || costLimits.HardLimitUSD > 0 || costLimits.PerRunUSD > 0 {
			c.CostLimits = &costLimits
			c.PricingFile = os.Getenv("PRICING_FILE")
		}
		return nil
	}
}
