package presenter

import "fmt"

// 步骤树归约：增量 upsert/状态/移除，以及全量清单 diff。
// steps_snapshot 是权威全量（core update_steps 出口），归约时
// 只对净变化发补丁，端侧不因全量事件整树重绘。

func normalizeStepStatus(s StepStatus) StepStatus {
	switch s {
	case StepPending, StepInProgress, StepDone, StepFailed, StepSkipped:
		return s
	default:
		return StepPending
	}
}

func (r *Reducer) applyStepUpsert(v *TurnView, in StepNode, ev Event, ps *patchSet) error {
	in.Status = normalizeStepStatus(in.Status)
	in.DetailRef.Preview = capPreview(in.DetailRef.Preview, r.cfg.PreviewRunes)
	if in.UpdatedAt.IsZero() {
		in.UpdatedAt = ev.At
	}
	if idx := v.findStep(in.ID); idx >= 0 {
		if v.Steps[idx] != in {
			v.Steps[idx] = in
			ps.upsertStep(in)
		}
	} else {
		if len(v.Steps) >= r.cfg.MaxSteps {
			return fmt.Errorf("%w: 步骤节点 %d", ErrCapacity, len(v.Steps))
		}
		v.Steps = append(v.Steps, in)
		ps.upsertStep(in)
	}
	r.emitParentChanges(v, ps)
	return nil
}

func (r *Reducer) applyStepStatus(v *TurnView, ev Event, ps *patchSet) error {
	status := normalizeStepStatus(ev.StepStatus)
	idx := v.findStep(ev.StepID)
	if idx < 0 {
		// 乱序：状态先于节点到达，建占位节点保留状态，
		// 后到的 upsert 补齐标题（标题为空即占位标记）。
		if len(v.Steps) >= r.cfg.MaxSteps {
			return fmt.Errorf("%w: 步骤节点 %d", ErrCapacity, len(v.Steps))
		}
		node := StepNode{ID: ev.StepID, Status: status, UpdatedAt: ev.At}
		v.Steps = append(v.Steps, node)
		ps.upsertStep(node)
		return nil
	}
	cur := &v.Steps[idx]
	if cur.Status != status {
		cur.Status = status
		cur.UpdatedAt = ev.At
		ps.upsertStep(*cur)
	}
	return nil
}

func (r *Reducer) applyStepRemoved(v *TurnView, ev Event, ps *patchSet) error {
	idx := v.findStep(ev.StepID)
	if idx < 0 {
		return nil
	}
	v.Steps = append(v.Steps[:idx], v.Steps[idx+1:]...)
	ps.removeStep(ev.StepID)
	// 子节点父悬空降级为根并保留状态，不连带删除。
	r.emitParentChanges(v, ps)
	return nil
}

func (r *Reducer) applyStepsSnapshot(v *TurnView, ev Event, ps *patchSet) error {
	incoming := make([]StepNode, 0, len(ev.StepNodes))
	seen := make(map[string]bool, len(ev.StepNodes))
	for i, n := range ev.StepNodes {
		if n.ID == "" {
			// core update_steps 无 ID：按位置派生稳定 ID，
			// 改名视为同节点更新而非删+增。
			n.ID = fmt.Sprintf("step-%d", i)
		}
		if seen[n.ID] {
			continue
		}
		seen[n.ID] = true
		n.Status = normalizeStepStatus(n.Status)
		n.DetailRef.Preview = capPreview(n.DetailRef.Preview, r.cfg.PreviewRunes)
		if n.UpdatedAt.IsZero() {
			n.UpdatedAt = ev.At
		}
		incoming = append(incoming, n)
	}
	if len(incoming) > r.cfg.MaxSteps {
		return fmt.Errorf("%w: 步骤节点 %d", ErrCapacity, len(incoming))
	}

	old := make(map[string]StepNode, len(v.Steps))
	for _, s := range v.Steps {
		old[s.ID] = s
	}
	// 移除不在新清单中的节点。
	for _, s := range v.Steps {
		if !seen[s.ID] {
			ps.removeStep(s.ID)
		}
	}
	// 顺序以新清单为准；仅内容变化的节点发 upsert。
	// UpdatedAt 不参与变化判定，避免每次全量都全树补丁。
	for _, n := range incoming {
		if prev, ok := old[n.ID]; ok {
			probe := n
			probe.UpdatedAt = prev.UpdatedAt
			probe.ParentMissing = prev.ParentMissing
			if probe == prev {
				n.UpdatedAt = prev.UpdatedAt
			} else {
				ps.upsertStep(n)
			}
		} else {
			ps.upsertStep(n)
		}
		// 回写（可能保留了旧 UpdatedAt）。
		for i := range incoming {
			if incoming[i].ID == n.ID {
				incoming[i] = n
			}
		}
	}
	v.Steps = incoming
	r.emitParentChanges(v, ps)
	return nil
}

// emitParentChanges 重算父悬空标记并为变化节点补发 upsert。
func (r *Reducer) emitParentChanges(v *TurnView, ps *patchSet) {
	for _, id := range v.refreshStepParents() {
		if idx := v.findStep(id); idx >= 0 {
			ps.upsertStep(v.Steps[idx])
		}
	}
}
