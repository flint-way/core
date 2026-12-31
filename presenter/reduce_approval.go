package presenter

import "fmt"

// 审批归约：产生 / 四结局 / 乱序与重复事件的幂等收口。

func (r *Reducer) applyApprovalRequested(v *TurnView, ev Event, ps *patchSet) error {
	in := *ev.Approval
	if idx := v.findApproval(in.ID); idx >= 0 {
		// 重复产生：已解决的不复活（乱序 resolved 先到时已留
		// 墓碑项），待处理的只补齐空字段，不重置队列位置。
		cur := &v.Approvals[idx]
		if cur.Status.IsResolved() {
			return nil
		}
		changed := false
		if cur.Title == "" && in.Title != "" {
			cur.Title = in.Title
			changed = true
		}
		if cur.Summary == "" && in.Summary != "" {
			cur.Summary = in.Summary
			changed = true
		}
		if cur.ToolName == "" && in.ToolName != "" {
			cur.ToolName = in.ToolName
			changed = true
		}
		if cur.ArgsRef.IsZero() && !in.ArgsRef.IsZero() {
			cur.ArgsRef = in.ArgsRef
			cur.ArgsRef.Preview = capPreview(cur.ArgsRef.Preview, r.cfg.PreviewRunes)
			changed = true
		}
		if changed {
			ps.upsertApproval(*cur)
		}
		return nil
	}

	pending := 0
	for _, a := range v.Approvals {
		if a.Status == ApprovalPending {
			pending++
		}
	}
	if pending >= r.cfg.MaxPendingApprovals {
		return fmt.Errorf("%w: 待处理审批 %d", ErrCapacity, pending)
	}
	if err := r.evictResolvedApprovals(v, ps); err != nil {
		return err
	}

	in.Status = ApprovalPending
	if in.Kind == "" {
		in.Kind = ApprovalTool
	}
	// L2 极高危禁止记住：产生端写错也在此纠正，安全口径单点收口。
	if in.RiskTier == RiskL2Critical {
		in.Rememberable = false
	}
	in.ArgsRef.Preview = capPreview(in.ArgsRef.Preview, r.cfg.PreviewRunes)
	in.Summary = capPreview(in.Summary, r.cfg.PreviewRunes)
	if in.RequestedAt.IsZero() {
		in.RequestedAt = ev.At
	}
	v.Approvals = append(v.Approvals, in)
	ps.upsertApproval(in)
	// 有待处理审批时阶段语义为等待确认（除非已终局）。
	if !v.Finished() && v.Phase != PhaseWaitingConfirm {
		v.Phase = PhaseWaitingConfirm
		ps.markMeta()
	}
	return nil
}

func (r *Reducer) applyApprovalResolved(v *TurnView, ev Event, ps *patchSet) error {
	idx := v.findApproval(ev.ApprovalID)
	if idx < 0 {
		// 乱序：结局先于产生到达。留已解决墓碑项，后到的产生
		// 事件不会把它复活成待处理（见 applyApprovalRequested）。
		if err := r.evictResolvedApprovals(v, ps); err != nil {
			return err
		}
		stub := PendingApproval{
			ID:         ev.ApprovalID,
			Kind:       ApprovalTool,
			Status:     ev.ApprovalStatus,
			Reason:     ev.Reason,
			Remembered: ev.Remembered && ev.ApprovalStatus == ApprovalApproved,
			ResolvedAt: ev.At,
		}
		v.Approvals = append(v.Approvals, stub)
		ps.upsertApproval(stub)
		return nil
	}
	cur := &v.Approvals[idx]
	if cur.Status.IsResolved() {
		return nil // 重复结局：首个结局为准，幂等
	}
	cur.Status = ev.ApprovalStatus
	cur.Reason = ev.Reason
	cur.ResolvedAt = ev.At
	// 只有批准且可记住时才记录记住；L2 恒不记。
	cur.Remembered = ev.Remembered && ev.ApprovalStatus == ApprovalApproved && cur.Rememberable
	ps.upsertApproval(*cur)
	return nil
}

// evictResolvedApprovals 在总量超限时淘汰最旧的已解决项并
// 发 remove 补丁；无可淘汰（全是待处理）时显式报错。
func (r *Reducer) evictResolvedApprovals(v *TurnView, ps *patchSet) error {
	for len(v.Approvals) >= r.cfg.MaxApprovals {
		idx := -1
		for i, a := range v.Approvals {
			if a.Status.IsResolved() {
				idx = i
				break
			}
		}
		if idx < 0 {
			return fmt.Errorf("%w: 审批总量 %d 且无已解决项可淘汰", ErrCapacity, len(v.Approvals))
		}
		removed := v.Approvals[idx]
		v.Approvals = append(v.Approvals[:idx], v.Approvals[idx+1:]...)
		ps.add(Patch{Op: PatchRemove, Entity: EntityApproval, ID: removed.ID})
	}
	return nil
}
