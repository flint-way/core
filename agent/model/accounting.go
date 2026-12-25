package model

import (
	"github.com/flint-way/core/agent/observability"
	"sync"
	"time"
)

// CostLimits 单会话 / 单次 Run 的美元预算。0 = 不限。
type CostLimits struct {
	SoftLimitUSD float64 `json:"soft_limit_usd"`
	HardLimitUSD float64 `json:"hard_limit_usd"`
	PerRunUSD    float64 `json:"per_run_usd"`
}

// CostEvent 携带成本核算事件负载：每轮计费后、触线时发布。
type CostEvent struct {
	Phase        string    `json:"phase"`
	Model        string    `json:"model"`
	RequestCost  float64   `json:"request_cost"`
	SessionCost  float64   `json:"session_cost"`
	RunCost      float64   `json:"run_cost"`
	SoftLimit    float64   `json:"soft_limit"`
	HardLimit    float64   `json:"hard_limit"`
	PerRunLimit  float64   `json:"per_run_limit"`
	RequestCount int       `json:"request_count"`
	Unmapped     bool      `json:"unmapped"`
	Timestamp    time.Time `json:"timestamp"`
}

// CostTracker 线程安全地累计会话 / 单 Run 的美元成本，并执行预算闸门。
type CostTracker struct {
	mu           sync.RWMutex
	limits       CostLimits
	sessionCost  float64
	runCost      float64
	requests     int
	softFired    bool
	perRunFired  bool
	lastModel    string
	lastUnmapped bool
	pricer       *Pricer
}

// NewCostTracker 创建成本跟踪器；limits 为零值时表示不限。
func NewCostTracker(limits CostLimits) *CostTracker {
	return &CostTracker{limits: limits, pricer: NewPricer()}
}

// PricerCost 用当前价目表算一次请求的美元成本。
func (c *CostTracker) PricerCost(model string, u observability.Usage) float64 {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	p := c.pricer
	c.mu.RUnlock()
	if p == nil {
		return 0
	}
	return p.CostUSD(model, u)
}

// SetPricer 替换价目表。
func (c *CostTracker) SetPricer(p *Pricer) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.pricer = p
	c.mu.Unlock()
}

// PricerSource 返回价目表来源（文件路径或 "builtin"）。
func (c *CostTracker) PricerSource() string {
	if c == nil {
		return "builtin"
	}
	c.mu.RLock()
	p := c.pricer
	c.mu.RUnlock()
	return p.Source()
}

// ResetRun 清零单 Run 累计（每次 Run 开始时调用）。
func (c *CostTracker) ResetRun() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.runCost = 0
	c.perRunFired = false
	c.mu.Unlock()
}

// ResetSession 清零会话累计（NewSession / SwitchSession 时调用）。
func (c *CostTracker) ResetSession() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.sessionCost = 0
	c.runCost = 0
	c.requests = 0
	c.softFired = false
	c.perRunFired = false
	c.mu.Unlock()
}

// Record 把一次请求的成本累加进会话 / Run，并返回应发布的事件。
func (c *CostTracker) Record(model string, u observability.Usage) *CostEvent {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests++
	cost := c.pricer.CostUSD(model, u)
	_, mapped := c.pricer.Lookup(model)
	c.sessionCost += cost
	c.runCost += cost
	u.CostUSD = cost
	c.lastModel = model
	c.lastUnmapped = !mapped && (u.PromptTokens+u.CompletionTokens) > 0
	ev := c.snapshotLocked("billed")
	if c.limits.SoftLimitUSD > 0 && !c.softFired && c.sessionCost >= c.limits.SoftLimitUSD {
		c.softFired = true
		ev = c.snapshotLocked("soft_limit")
	}
	if c.limits.HardLimitUSD > 0 && c.sessionCost >= c.limits.HardLimitUSD {
		ev = c.snapshotLocked("hard_limit")
	}
	if c.limits.PerRunUSD > 0 && !c.perRunFired && c.runCost >= c.limits.PerRunUSD {
		c.perRunFired = true
		ev = c.snapshotLocked("per_run")
	}
	return ev
}

// HardLimitExceeded 报告会话硬限是否已触线。
func (c *CostTracker) HardLimitExceeded() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.limits.HardLimitUSD > 0 && c.sessionCost >= c.limits.HardLimitUSD
}

// PerRunExceeded 报告本次 Run 的预算是否已触线。
func (c *CostTracker) PerRunExceeded() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.limits.PerRunUSD > 0 && c.runCost >= c.limits.PerRunUSD
}

// Snapshot 返回当前累计值（供 /api/cost）。
func (c *CostTracker) Snapshot() CostEvent {
	if c == nil {
		return CostEvent{Phase: "snapshot"}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return *c.snapshotLocked("snapshot")
}

// Limits 返回当前预算配置。
func (c *CostTracker) Limits() CostLimits {
	if c == nil {
		return CostLimits{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.limits
}

// SetLimits 更新预算配置（运行时可调）。
func (c *CostTracker) SetLimits(l CostLimits) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.limits = l
	c.softFired = false
	c.perRunFired = false
	c.mu.Unlock()
}

func (c *CostTracker) snapshotLocked(phase string) *CostEvent {
	return &CostEvent{
		Phase:        phase,
		Model:        c.lastModel,
		SessionCost:  c.sessionCost,
		RunCost:      c.runCost,
		SoftLimit:    c.limits.SoftLimitUSD,
		HardLimit:    c.limits.HardLimitUSD,
		PerRunLimit:  c.limits.PerRunUSD,
		RequestCount: c.requests,
		Unmapped:     c.lastUnmapped,
		Timestamp:    time.Now(),
	}
}

// CostSnapshotForAPI 是 /api/cost 的响应结构。
type CostSnapshotForAPI struct {
	Phase       string     `json:"phase"`
	Model       string     `json:"model"`
	SessionCost float64    `json:"session_cost"`
	RunCost     float64    `json:"run_cost"`
	Limits      CostLimits `json:"limits"`
	Requests    int        `json:"requests"`
	Unmapped    bool       `json:"unmapped"`
	PricingSrc  string     `json:"pricing_source"`
	Pricer      *Pricer    `json:"-"`
}
