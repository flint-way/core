package proactive

import (
	"context"
	"strings"
	"time"
)

// Candidate 是门控判断的输入：本次唤醒、agent 输出与近期投递历史。
type Candidate struct {
	Wakeup Wakeup
	Output string
	// Now 是判断时刻（Engine 注入的时钟）。
	Now time.Time
	// History 是近期投递历史，最新在前（Store.Recent 顺序）。
	History []Delivery
}

// Decision 是门控决策结果，带机器可读 Code 与人类可读 Reason。
type Decision struct {
	Allow  bool
	Code   string // ok / empty / duplicate / quiet_hours / min_interval / rate_limit / 自定义
	Reason string
}

// Judge 判断一次 agent 输出是否值得打扰用户。宿主可注入 LLM 判断等实现。
type Judge interface {
	Judge(ctx context.Context, c Candidate) Decision
}

// JudgeFunc 把普通函数适配为 Judge。
type JudgeFunc func(ctx context.Context, c Candidate) Decision

// Judge 实现 Judge。
func (f JudgeFunc) Judge(ctx context.Context, c Candidate) Decision { return f(ctx, c) }

// QuietHours 是免打扰时段（本地小时，StartHour 含、EndHour 不含）。
// 支持跨午夜，如 {StartHour: 23, EndHour: 7} 表示 23:00–次日 07:00。
// StartHour == EndHour 表示不启用。Location 为 nil 时用 Now 自身时区。
type QuietHours struct {
	StartHour int
	EndHour   int
	Location  *time.Location
}

// Contains 判断 t 是否落在免打扰时段内。
func (q *QuietHours) Contains(t time.Time) bool {
	if q == nil || q.StartHour == q.EndHour {
		return false
	}
	if q.Location != nil {
		t = t.In(q.Location)
	}
	h := t.Hour()
	if q.StartHour < q.EndHour {
		return h >= q.StartHour && h < q.EndHour
	}
	return h >= q.StartHour || h < q.EndHour
}

// GateConfig 是默认规则门控 RuleGate 的配置；零值即「仅抑制空结果与重复内容」。
type GateConfig struct {
	// QuietHours 免打扰时段，nil 不启用。
	QuietHours *QuietHours
	// RateLimit 是 RateWindow 窗口内最多投递次数，<=0 不限。
	RateLimit int
	// RateWindow 是限频窗口；RateLimit > 0 且窗口 <=0 时按 1 小时计。
	RateWindow time.Duration
	// MinInterval 是两次投递的最小间隔，<=0 不限。
	MinInterval time.Duration
	// DedupWindow 是内容去重回望窗口：与窗口内任一投递内容相同即抑制。
	// <=0 表示与全部历史（Engine 提供的 History 范围内）比对。
	DedupWindow time.Duration
	// AllowEmpty 为 true 时空输出也允许投递（默认抑制）。
	AllowEmpty bool
}

// RuleGate 是 Judge 的默认规则实现，无状态：完全依据 Candidate.History 判断，
// 因此可安全并发调用，历史持久化重启后门控行为保持一致。
// 判断顺序：空结果 → 内容去重 → 免打扰 → 最小间隔 → 频率上限。
type RuleGate struct {
	cfg GateConfig
}

// NewRuleGate 创建规则门控。
func NewRuleGate(cfg GateConfig) *RuleGate {
	if cfg.RateLimit > 0 && cfg.RateWindow <= 0 {
		cfg.RateWindow = time.Hour
	}
	return &RuleGate{cfg: cfg}
}

// Config 返回门控配置副本。
func (g *RuleGate) Config() GateConfig { return g.cfg }

// Judge 实现 Judge。
func (g *RuleGate) Judge(_ context.Context, c Candidate) Decision {
	if !g.cfg.AllowEmpty && strings.TrimSpace(c.Output) == "" {
		return Decision{Code: "empty", Reason: "agent 输出为空，无事可报"}
	}

	// DedupKey 去重：同一触发源同一 key 已投递过则抑制（即使正文
	// 不同，如晨报文案微变）。历史经 FileStore 持久化后，重启
	// 重触发同一 key 也不会重复投递。受 DedupWindow 约束同内容去重。
	if key := c.Wakeup.DedupKey; key != "" {
		for _, d := range c.History {
			if d.DedupKey != key {
				continue
			}
			if d.Source != "" && c.Wakeup.TriggerID != "" && d.Source != c.Wakeup.TriggerID {
				continue
			}
			if g.cfg.DedupWindow > 0 && c.Now.Sub(d.CreatedAt) > g.cfg.DedupWindow {
				continue
			}
			return Decision{Code: "duplicate", Reason: "同一 DedupKey 已投递（key 去重）"}
		}
	}

	hash := ContentHash(c.Output)
	for _, d := range c.History {
		if g.cfg.DedupWindow > 0 && c.Now.Sub(d.CreatedAt) > g.cfg.DedupWindow {
			continue
		}
		dh := d.Hash
		if dh == "" {
			dh = ContentHash(d.Body)
		}
		if dh == hash {
			return Decision{Code: "duplicate", Reason: "与近期投递内容相同（hash 去重）"}
		}
	}

	if g.cfg.QuietHours.Contains(c.Now) {
		return Decision{Code: "quiet_hours", Reason: "处于免打扰时段"}
	}

	if len(c.History) > 0 && g.cfg.MinInterval > 0 {
		last := c.History[0].CreatedAt
		if c.Now.Sub(last) < g.cfg.MinInterval {
			return Decision{Code: "min_interval", Reason: "距上次投递未满最小间隔"}
		}
	}

	if g.cfg.RateLimit > 0 {
		count := 0
		for _, d := range c.History {
			if c.Now.Sub(d.CreatedAt) < g.cfg.RateWindow {
				count++
			}
		}
		if count >= g.cfg.RateLimit {
			return Decision{Code: "rate_limit", Reason: "窗口内投递次数已达上限"}
		}
	}

	return Decision{Allow: true, Code: "ok", Reason: "值得打扰"}
}
