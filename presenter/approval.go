package presenter

import "time"

// ApprovalKind 区分审批来源。工具审批与计划审批共用同一队列
// 语义，端侧按 Kind 选文案，不另建状态机。
type ApprovalKind string

const (
	ApprovalTool ApprovalKind = "tool"
	ApprovalPlan ApprovalKind = "plan"
)

// ApprovalStatus 是审批项的生命周期状态。四结局（批准/拒绝/
// 超时/取消）与待处理一起构成完整集合，重启恢复走取消结局
// 并在 Reason 中注明，绝不假装仍可批准。
type ApprovalStatus string

const (
	ApprovalPending   ApprovalStatus = "pending"
	ApprovalApproved  ApprovalStatus = "approved"
	ApprovalRejected  ApprovalStatus = "rejected"
	ApprovalTimedOut  ApprovalStatus = "timed_out"
	ApprovalCancelled ApprovalStatus = "cancelled"
)

// IsResolved 报告审批是否已落入四结局之一。
func (s ApprovalStatus) IsResolved() bool {
	switch s {
	case ApprovalApproved, ApprovalRejected, ApprovalTimedOut, ApprovalCancelled:
		return true
	}
	return false
}

// RiskTier 与 core 风险分级字符串对齐（跨端契约，不要改名）：
// L0_SAFE 自动放行不进队列；L1_ELEVATED 可记住；L2_CRITICAL
// 逐次审批禁止记住；L3_FORBIDDEN 硬拦截不进队列。
type RiskTier string

const (
	RiskL1Elevated RiskTier = "L1_ELEVATED"
	RiskL2Critical RiskTier = "L2_CRITICAL"
)

// PendingApproval 是审批队列的一项纯语义投影：零 UI 布局字段。
// 工具参数走引用制（ArgsRef），Summary 是人话摘要，端侧直接
// 渲染，不再各自拼参数。
type PendingApproval struct {
	ID       string       `json:"id"`
	Kind     ApprovalKind `json:"kind"`
	ToolName string       `json:"tool_name,omitempty"`
	Title    string       `json:"title"`
	Summary  string       `json:"summary,omitempty"`
	ArgsRef  Ref          `json:"args_ref,omitempty"`
	RiskTier RiskTier     `json:"risk_tier,omitempty"`
	// Rememberable 为真时端侧可提供「记住此选择」；L2 恒为假
	// （归约时强制纠正，产生端写错也不放行）。
	Rememberable bool           `json:"rememberable,omitempty"`
	Status       ApprovalStatus `json:"status"`
	// Reason 是结局原因（拒绝理由/超时/重启取消等），人话。
	Reason      string    `json:"reason,omitempty"`
	Remembered  bool      `json:"remembered,omitempty"`
	RequestedAt time.Time `json:"requested_at,omitempty"`
	ExpiresAt   time.Time `json:"expires_at,omitempty"`
	ResolvedAt  time.Time `json:"resolved_at,omitempty"`
}

// PendingApprovals 按入队顺序返回全部待处理审批（队列序）。
// 端侧展示队首或整队都从这里取，不自行排序。
func (v TurnView) PendingApprovals() []PendingApproval {
	var out []PendingApproval
	for _, a := range v.Approvals {
		if a.Status == ApprovalPending {
			out = append(out, a)
		}
	}
	return out
}

// HeadApproval 返回队首待处理审批（下一个要用户决策的）。
func (v TurnView) HeadApproval() (PendingApproval, bool) {
	for _, a := range v.Approvals {
		if a.Status == ApprovalPending {
			return a, true
		}
	}
	return PendingApproval{}, false
}

// ExpiredApprovals 返回已过 ExpiresAt 仍待处理的审批 ID。
// presenter 无时钟、无定时器：由 core/端侧周期调用本函数，
// 再以 approval_resolved(timed_out) 事件回灌，超时语义三端一致。
func (v TurnView) ExpiredApprovals(now time.Time) []string {
	var out []string
	for _, a := range v.Approvals {
		if a.Status == ApprovalPending && !a.ExpiresAt.IsZero() && !now.Before(a.ExpiresAt) {
			out = append(out, a.ID)
		}
	}
	return out
}

func (v *TurnView) findApproval(id string) int {
	for i := range v.Approvals {
		if v.Approvals[i].ID == id {
			return i
		}
	}
	return -1
}
