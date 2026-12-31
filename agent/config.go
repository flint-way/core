package agent

import "time"

// AgentConfig 是 Agent 的只读配置面：构造期定型、运行期只读的标量
// 配置（模型端点、步数/预算、水位线、功能开关、路径）从 Agent 的
// 运行态字段中抽出，Agent 以匿名嵌入持有它。
//
// 兼容边界（P1 渐进拆分，三端零改动）：
//   - 字段名与 JSON tag 与拆分前 Agent 上的同名字段逐字一致，
//     匿名嵌入使 ag.Model / ag.WorkDir 等提升访问与 JSON 扁平
//     序列化键集合不变；仅 JSON 键序随嵌入位置变化（语义不变）。
//   - 复合字面量 &Agent{Model: ...} 在当前 Go 工具链下仍可写
//     （提升字段作字面量键，core 内 options/multiagent/replay
//     与三端构造均已实测编译通过），也可写 AgentConfig: 字面量。
//   - 「只读」是约定而非强制：三端仍有构造后直赋（WorkDir/MaxStep/
//     BaseUrl 等存量路径），本步不收紧；新代码应经 Option 构造、
//     经 ConfigSnapshot() 读取，不要运行期改写。
//
// 与 options.go 的 Config 区分：Config 是构造入参（Option 的载体，
// 含 Providers/Stores/Tools 等装配项），AgentConfig 是构造完成后
// Agent 持有的配置快照面，两者字段命名沿各自历史（BaseURL/APIKey
// 对 BaseUrl/ApiKey），不要混用。
type AgentConfig struct {
	SystemPrompt string `json:"systemPrompt"`
	Model        string `json:"model"`
	BaseUrl      string `json:"baseUrl"`
	ApiKey       string `json:"apiKey"`

	MaxStep            int64 `json:"max_step"` // <=0 表示不限步数（受 Doom Loop 熔断、MaxRunDuration 与 TokenBudget 兜底）
	SubAgentMaxStep    int64 `json:"sub_agent_max_step,omitempty"`
	SubAgentMaxDepth   int   `json:"sub_agent_max_depth,omitempty"`  // 子智能体嵌套深度上限；0 = 不限
	SubAgentConcurrent int   `json:"sub_agent_concurrent,omitempty"` // 同时运行的子智能体数上限；0 = 不限
	AdaptiveSteps      bool  `json:"adaptive_steps,omitempty"`
	StepExtendSize     int   `json:"step_extend_size,omitempty"`
	// MaxHistory 历史条数硬上限（0 = 不限条数，由 Token 水位线治理攒批压缩）。
	MaxHistory int `json:"max_history"`
	// MaxContextTokens 显式攒批压缩触发水位（Token）；0 = 按模型窗口动态计算
	// （默认触发 70% / 目标 30%）。显式设置优先于动态窗口。
	MaxContextTokens int `json:"max_context_tokens"`
	// ModelContextWindow 显式模型上下文窗口（Token）；0 = 内置模型族表匹配，
	// 未知模型回退保守假设。仅在 MaxContextTokens 未显式设置时参与水位计算。
	ModelContextWindow int `json:"model_context_window,omitempty"`
	// CompactTriggerRatio / CompactTargetRatio 攒批压缩触发/目标水位比例
	// （占窗口；0 = 默认 0.70 / 0.30）。
	CompactTriggerRatio float64 `json:"compact_trigger_ratio,omitempty"`
	CompactTargetRatio  float64 `json:"compact_target_ratio,omitempty"`
	Profile             string  `json:"profile"`
	WorkDir             string  `json:"work_dir,omitempty"`
	AuditLogPath        string  `json:"-"`
	EnableFileMentions  bool    `json:"enable_file_mentions"`
	EnableMemory        bool    `json:"enable_memory"`
	EnableRAG           bool    `json:"enable_rag"`
	AutoInjectRAG       bool    `json:"auto_inject_rag"`
	RAGDir              string  `json:"rag_dir"`
	// TokenBudget 单会话 token 预算（0 = 不限）。超限时 runLoopCore 直接中止并提示。
	TokenBudget int64 `json:"token_budget"`
	// ToolTimeout 单工具默认超时（<=0 时回退默认 60s；SubAgentTool 使用自身 180s 超时）。
	ToolTimeout time.Duration `json:"-"`
	// MaxRunDuration 单次 Run 的最大总时长预算（<=0 表示不限，默认 10m；超限触发软着陆总结）。
	MaxRunDuration time.Duration `json:"-"`
	// ToolMaxRetries 只读工具（L0_SAFE）瞬态失败最大重试次数。
	ToolMaxRetries   int  `json:"tool_max_retries,omitempty"`
	EnableExperience bool `json:"enable_experience"`
	// ScratchDir 大工具输出落盘目录（为空时回退 ~/.flintway/scratch）。
	ScratchDir string `json:"-"`
	// EnablePromptCache 是否附加 Prompt Cache 断点（稳定前缀 + 历史滚动断点）。
	EnablePromptCache bool `json:"enable_prompt_cache,omitempty"`
	// PromptCacheTTL Prompt Cache 断点 TTL（"" = 默认 "1h"；"5m" = 厂商默认短 TTL）。
	PromptCacheTTL string `json:"prompt_cache_ttl,omitempty"`
	// TraceDir 运行态 JSONL 轨迹目录（默认 ~/.flintway/traces）。
	TraceDir string `json:"-"`
	// DisableTrace 关闭磁盘轨迹记录。
	DisableTrace bool `json:"-"`
	// AvailableModels 可选模型列表（与 modelEndpoints 等端点运行态
	// 分开：本字段是构造期配置，端点切换状态仍留在 Agent）。
	AvailableModels []string
}

// ConfigSnapshot 返回当前配置的只读副本（AvailableModels 深拷贝），
// 供三端展示/诊断读取，避免直接持有 Agent 内部配置面。
func (a *Agent) ConfigSnapshot() AgentConfig {
	cfg := a.AgentConfig
	if cfg.AvailableModels != nil {
		cfg.AvailableModels = append([]string(nil), cfg.AvailableModels...)
	}
	return cfg
}
