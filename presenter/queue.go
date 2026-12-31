package presenter

import "time"

// InputMode 与 core 排队输入模式字符串对齐（跨端契约）。
type InputMode string

const (
	InputSteer    InputMode = "steer"    // 下一步注入引导
	InputInject   InputMode = "inject"   // 注入上下文
	InputFollowUp InputMode = "followup" // 本轮结束后续跑
	InputPreempt  InputMode = "preempt"  // 主人模式立即抢占
)

// QueuedStatus 是排队输入的生命周期：排队中 → 被消费 / 本轮
// 结束仍未消费（deferred，绝不静默消失）/ 被清理。
type QueuedStatus string

const (
	QueuedWaiting  QueuedStatus = "queued"
	QueuedConsumed QueuedStatus = "consumed"
	QueuedDeferred QueuedStatus = "deferred"
	QueuedCleared  QueuedStatus = "cleared"
)

// ConsumedHow 记录排队项被消费的方式，与 core 抢占/注入出口对齐。
type ConsumedHow string

const (
	ConsumedSteered   ConsumedHow = "steered"
	ConsumedInjected  ConsumedHow = "injected"
	ConsumedPreempted ConsumedHow = "preempted"
)

// QueuedItem 是排队输入的语义投影。正文走引用制，Preview 供
// 队列气泡速览；端侧按 ID 对账移除/标记，不靠文本匹配。
type QueuedItem struct {
	ID             string       `json:"id"`
	Mode           InputMode    `json:"mode"`
	Ref            Ref          `json:"ref,omitempty"`
	AttachmentRefs []Ref        `json:"attachment_refs,omitempty"`
	Status         QueuedStatus `json:"status"`
	ConsumedHow    ConsumedHow  `json:"consumed_how,omitempty"`
	QueuedAt       time.Time    `json:"queued_at,omitempty"`
	ResolvedAt     time.Time    `json:"resolved_at,omitempty"`
}

// PreemptState 记录最近一次主人打断的语义结果：哪些排队项被
// drain 注入、半截回复是否被丢弃、清理了多少过期队列。端侧
// 据此渲染「已被打断」标记——打断后正文为空也必须有标记，
// 不许出现无解释的空气泡。
type PreemptState struct {
	At                time.Time `json:"at,omitempty"`
	Step              int       `json:"step,omitempty"`
	ConsumedIDs       []string  `json:"consumed_ids,omitempty"`
	DiscardedPartial  bool      `json:"discarded_partial,omitempty"`
	ClearedQueueCount int       `json:"cleared_queue_count,omitempty"`
}

// WaitingQueue 按入队顺序返回仍在排队的输入。
func (v TurnView) WaitingQueue() []QueuedItem {
	var out []QueuedItem
	for _, q := range v.Queue {
		if q.Status == QueuedWaiting {
			out = append(out, q)
		}
	}
	return out
}

// DeferredQueue 返回本轮结束仍未消费的排队输入（上层据此决定
// 是否自动开启下一轮）。
func (v TurnView) DeferredQueue() []QueuedItem {
	var out []QueuedItem
	for _, q := range v.Queue {
		if q.Status == QueuedDeferred {
			out = append(out, q)
		}
	}
	return out
}

func (v *TurnView) findQueued(id string) int {
	for i := range v.Queue {
		if v.Queue[i].ID == id {
			return i
		}
	}
	return -1
}
