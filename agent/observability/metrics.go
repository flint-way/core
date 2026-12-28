package observability

import (
	"sync"
	"time"
)

// PromptTokensDetails OpenAI / DeepSeek 兼容的提示词缓存明细。
type PromptTokensDetails struct {
	CachedTokens int `json:"cached_tokens,omitempty"`
}

// Usage 记录单次或累计的 Token 消耗及 Prompt Cache 命中情况。
type Usage struct {
	PromptTokens             int                  `json:"prompt_tokens"`
	CompletionTokens         int                  `json:"completion_tokens"`
	TotalTokens              int                  `json:"total_tokens"`
	PromptTokensDetails      *PromptTokensDetails `json:"prompt_tokens_details,omitempty"`
	CacheReadInputTokens     int                  `json:"cache_read_input_tokens,omitempty"`
	CacheCreationInputTokens int                  `json:"cache_creation_input_tokens,omitempty"`
	CostUSD                  float64              `json:"cost_usd,omitempty"`
	modelName                string               // RecordLLM 按模型分账用，不序列化
}

// WithModel 返回携带模型名的 Usage 副本，供 RecordLLM 按模型分账。
func (u Usage) WithModel(name string) Usage {
	u.modelName = name
	return u
}

// ModelName 返回关联模型名。
func (u Usage) ModelName() string {
	return u.modelName
}

// TotalInputTokens 返回本次请求的总输入 Token 数（命中率分母）。
// Anthropic 口径 PromptTokens 不含 cache_read/cache_creation，需三者相加；
// OpenAI 口径 PromptTokens 已含 cached_tokens，直接取 PromptTokens。
func (u Usage) TotalInputTokens() int {
	if u.CacheReadInputTokens > 0 || u.CacheCreationInputTokens > 0 {
		return u.PromptTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
	}
	return u.PromptTokens
}

// CacheHitRate 返回本次请求 cache_read / 总输入 的命中率（无输入时为 0）。
func (u Usage) CacheHitRate() float64 {
	total := u.TotalInputTokens()
	if total <= 0 {
		return 0
	}
	rate := float64(u.CachedPromptTokens()) / float64(total)
	if rate > 1 {
		rate = 1
	}
	return rate
}

// CachedPromptTokens 返回本次请求命中的缓存输入 Token 数（兼容 OpenAI 与 Anthropic 格式）。
func (u Usage) CachedPromptTokens() int {
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
		return u.PromptTokensDetails.CachedTokens
	}
	if u.CacheReadInputTokens > 0 {
		return u.CacheReadInputTokens
	}
	return 0
}

// ToolStat 记录单个工具的调用统计。
type ToolStat struct {
	Calls           int64   `json:"calls"`
	Success         int64   `json:"success"`
	Failures        int64   `json:"failures"`
	TotalDurationMs int64   `json:"total_duration_ms"`
	AvgDurationMs   float64 `json:"avg_duration_ms"`
}

// MetricsSnapshot 是可安全序列化给前端/CLI 的只读指标快照。
type MetricsSnapshot struct {
	TotalRequests       int64 `json:"total_requests"`
	FailedRequests      int64 `json:"failed_requests"`
	PromptTokens        int64 `json:"prompt_tokens"`
	CompletionTokens    int64 `json:"completion_tokens"`
	TotalTokens         int64 `json:"total_tokens"`
	CachedPromptTokens  int64 `json:"cached_prompt_tokens"`
	CacheCreationTokens int64 `json:"cache_creation_tokens"`
	// CacheHitRate 累计 cache_read / 总输入；LastCacheHitRate 为最近一轮命中率。
	CacheHitRate     float64 `json:"cache_hit_rate"`
	LastCacheHitRate float64 `json:"last_cache_hit_rate"`
	// PrefixHashChanges 稳定前缀哈希变化次数（每次变化意味着缓存前缀失效）；
	// Compactions 攒批压缩（摘要修剪）执行次数。
	PrefixHashChanges int64                `json:"prefix_hash_changes"`
	Compactions       int64                `json:"compactions"`
	CostUSD           float64              `json:"cost_usd"`
	CostByModel       map[string]float64   `json:"cost_by_model"`
	LastLatencyMs     int64                `json:"last_latency_ms"`
	AvgLatencyMs      float64              `json:"avg_latency_ms"`
	Tools             map[string]*ToolStat `json:"tools"`
}

// Metrics 线程安全地收集 Agent 运行时的 LLM 与工具指标。
type Metrics struct {
	mu                  sync.RWMutex
	totalRequests       int64
	failedRequests      int64
	promptTokens        int64
	completionTokens    int64
	totalTokens         int64
	cachedPromptTokens  int64
	cacheCreationTokens int64
	totalInputTokens    int64
	lastCacheHitRate    float64
	lastPrefixHash      string
	prefixHashChanges   int64
	compactions         int64
	costUSD             float64
	costByModel         map[string]float64
	totalLatencyMs      int64
	lastLatencyMs       int64
	tools               map[string]*ToolStat
}

// NewMetrics 创建指标收集器。
func NewMetrics() *Metrics {
	return &Metrics{
		tools:       make(map[string]*ToolStat),
		costByModel: make(map[string]float64),
	}
}

// RecordLLM 记录一次 LLM 请求的耗时、Token 消耗与成败。
func (m *Metrics) RecordLLM(usage Usage, latency time.Duration, err error) {
	if m == nil {
		return
	}
	ms := latency.Milliseconds()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.totalRequests++
	m.totalLatencyMs += ms
	m.lastLatencyMs = ms
	if err != nil {
		m.failedRequests++
	}
	m.promptTokens += int64(usage.PromptTokens)
	m.completionTokens += int64(usage.CompletionTokens)
	m.cachedPromptTokens += int64(usage.CachedPromptTokens())
	if usage.TotalInputTokens() > 0 {
		m.totalInputTokens += int64(usage.TotalInputTokens())
		m.lastCacheHitRate = usage.CacheHitRate()
	}
	if usage.CacheCreationInputTokens > 0 {
		m.cacheCreationTokens += int64(usage.CacheCreationInputTokens)
	}
	if usage.TotalTokens > 0 {
		m.totalTokens += int64(usage.TotalTokens)
	} else if usage.PromptTokens+usage.CompletionTokens > 0 {
		m.totalTokens += int64(usage.PromptTokens + usage.CompletionTokens)
	}
	if usage.CostUSD > 0 {
		m.costUSD += usage.CostUSD
		if m.costByModel == nil {
			m.costByModel = make(map[string]float64)
		}
		key := usage.modelName
		if key == "" {
			key = "unknown"
		}
		m.costByModel[key] += usage.CostUSD
	}
}

// RecordPrefixHash 记录本轮稳定前缀哈希；与上一轮不同则计一次前缀变化
// 并返回 true（首次记录不算变化）。前缀变化意味着 Prompt Cache 整段失效，
// 宿主可据此排查 system/工具定义的易变注入。
func (m *Metrics) RecordPrefixHash(hash string) bool {
	if m == nil || hash == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lastPrefixHash == "" {
		m.lastPrefixHash = hash
		return false
	}
	if m.lastPrefixHash == hash {
		return false
	}
	m.lastPrefixHash = hash
	m.prefixHashChanges++
	return true
}

// RecordCompaction 记录一次攒批压缩（摘要修剪）执行。
func (m *Metrics) RecordCompaction() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.compactions++
	m.mu.Unlock()
}

// RecordTool 记录一次工具调用的耗时与成败。
func (m *Metrics) RecordTool(name string, latency time.Duration, err error) {
	if m == nil || name == "" {
		return
	}
	ms := latency.Milliseconds()
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.tools[name]
	if !ok {
		st = &ToolStat{}
		m.tools[name] = st
	}
	st.Calls++
	st.TotalDurationMs += ms
	st.AvgDurationMs = float64(st.TotalDurationMs) / float64(st.Calls)
	if err != nil {
		st.Failures++
	} else {
		st.Success++
	}
}

// Snapshot 返回当前指标的深拷贝快照。
func (m *Metrics) Snapshot() MetricsSnapshot {
	if m == nil {
		return MetricsSnapshot{Tools: map[string]*ToolStat{}}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var avg float64
	if m.totalRequests > 0 {
		avg = float64(m.totalLatencyMs) / float64(m.totalRequests)
	}
	toolsCopy := make(map[string]*ToolStat, len(m.tools))
	for k, v := range m.tools {
		cp := *v
		toolsCopy[k] = &cp
	}
	costByModelCopy := make(map[string]float64, len(m.costByModel))
	for k, v := range m.costByModel {
		costByModelCopy[k] = v
	}
	var cacheHitRate float64
	if m.totalInputTokens > 0 && m.cachedPromptTokens > 0 {
		cacheHitRate = float64(m.cachedPromptTokens) / float64(m.totalInputTokens)
		if cacheHitRate > 1 {
			cacheHitRate = 1
		}
	}
	return MetricsSnapshot{
		TotalRequests:       m.totalRequests,
		FailedRequests:      m.failedRequests,
		PromptTokens:        m.promptTokens,
		CompletionTokens:    m.completionTokens,
		TotalTokens:         m.totalTokens,
		CachedPromptTokens:  m.cachedPromptTokens,
		CacheCreationTokens: m.cacheCreationTokens,
		CacheHitRate:        cacheHitRate,
		LastCacheHitRate:    m.lastCacheHitRate,
		PrefixHashChanges:   m.prefixHashChanges,
		Compactions:         m.compactions,
		CostUSD:             m.costUSD,
		CostByModel:         costByModelCopy,
		LastLatencyMs:       m.lastLatencyMs,
		AvgLatencyMs:        avg,
		Tools:               toolsCopy,
	}
}
