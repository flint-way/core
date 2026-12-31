package presenter

import "fmt"

// 排队/打断归约：入队、消费、清理、主人抢占、deferred 出口。

func (r *Reducer) applyInputQueued(v *TurnView, ev Event, ps *patchSet) error {
	in := *ev.Queued
	if idx := v.findQueued(in.ID); idx >= 0 {
		// 重复入队：已消费/清理的不复活；仍排队/延期的是
		// core 侧编辑/提升（UpdateQueuedInput/Promote）后的
		// 全量回吐，更新模式与预览，队列位置不变。
		cur := &v.Queue[idx]
		if cur.Status != QueuedWaiting && cur.Status != QueuedDeferred {
			return nil
		}
		mode := in.Mode
		switch mode {
		case InputSteer, InputInject, InputFollowUp, InputPreempt:
		default:
			mode = cur.Mode
		}
		ref := in.Ref
		ref.Preview = capPreview(ref.Preview, r.cfg.PreviewRunes)
		atts := append([]Ref(nil), in.AttachmentRefs...)
		for i := range atts {
			atts[i].Preview = capPreview(atts[i].Preview, r.cfg.PreviewRunes)
		}
		if cur.Mode == mode && cur.Ref == ref && equalRefs(cur.AttachmentRefs, atts) {
			return nil
		}
		cur.Mode = mode
		if !ref.IsZero() {
			cur.Ref = ref
		}
		if atts != nil {
			cur.AttachmentRefs = atts
		}
		ps.upsertQueued(*cur)
		return nil
	}
	waiting := 0
	for _, q := range v.Queue {
		if q.Status == QueuedWaiting {
			waiting++
		}
	}
	if waiting >= r.cfg.MaxWaitingQueue {
		return fmt.Errorf("%w: 排队输入 %d", ErrCapacity, waiting)
	}
	if err := r.evictResolvedQueue(v, ps); err != nil {
		return err
	}
	switch in.Mode {
	case InputSteer, InputInject, InputFollowUp, InputPreempt:
	default:
		in.Mode = InputInject // 与 core normalizeInputMode 同口径
	}
	in.Status = QueuedWaiting
	in.Ref.Preview = capPreview(in.Ref.Preview, r.cfg.PreviewRunes)
	for i := range in.AttachmentRefs {
		in.AttachmentRefs[i].Preview = capPreview(in.AttachmentRefs[i].Preview, r.cfg.PreviewRunes)
	}
	if in.QueuedAt.IsZero() {
		in.QueuedAt = ev.At
	}
	v.Queue = append(v.Queue, in)
	ps.upsertQueued(in)
	return nil
}

func (r *Reducer) applyInputResolved(v *TurnView, ev Event, ps *patchSet, status QueuedStatus) error {
	ids := ev.QueuedIDs
	if ev.QueuedID != "" {
		ids = append([]string{ev.QueuedID}, ids...)
	}
	for _, id := range ids {
		idx := v.findQueued(id)
		if idx < 0 {
			// 乱序：消费/清理先于入队到达，留墓碑防复活。
			if err := r.evictResolvedQueue(v, ps); err != nil {
				return err
			}
			stub := QueuedItem{ID: id, Mode: InputInject, Status: status, ResolvedAt: ev.At}
			if status == QueuedConsumed {
				stub.ConsumedHow = ev.ConsumedHow
			}
			v.Queue = append(v.Queue, stub)
			ps.upsertQueued(stub)
			continue
		}
		cur := &v.Queue[idx]
		if cur.Status != QueuedWaiting && cur.Status != QueuedDeferred {
			continue // 已收口，幂等
		}
		cur.Status = status
		if status == QueuedConsumed {
			cur.ConsumedHow = ev.ConsumedHow
		}
		cur.ResolvedAt = ev.At
		ps.upsertQueued(*cur)
	}
	return nil
}

func (r *Reducer) applyPreempted(v *TurnView, ev Event, ps *patchSet) error {
	p := *ev.Preempt
	p.ConsumedIDs = append([]string(nil), ev.Preempt.ConsumedIDs...)
	if p.At.IsZero() {
		p.At = ev.At
	}
	// drain 的排队项逐项标记消费（混排一条不漏，按 ID 对账）。
	for _, id := range p.ConsumedIDs {
		idx := v.findQueued(id)
		if idx < 0 {
			if err := r.evictResolvedQueue(v, ps); err != nil {
				return err
			}
			stub := QueuedItem{
				ID: id, Mode: InputPreempt, Status: QueuedConsumed,
				ConsumedHow: ConsumedPreempted, ResolvedAt: ev.At,
			}
			v.Queue = append(v.Queue, stub)
			ps.upsertQueued(stub)
			continue
		}
		cur := &v.Queue[idx]
		if cur.Status == QueuedWaiting || cur.Status == QueuedDeferred {
			cur.Status = QueuedConsumed
			cur.ConsumedHow = ConsumedPreempted
			cur.ResolvedAt = ev.At
			ps.upsertQueued(*cur)
		}
	}
	v.Preempt = &p
	if p.Step != 0 {
		v.Step = p.Step
	}
	if !v.Finished() {
		v.Phase = PhasePreempting
	}
	ps.markMeta()
	return nil
}

func (r *Reducer) applyQueueDeferred(v *TurnView, ev Event, ps *patchSet) error {
	// 本轮结束仍有未消费排队输入：逐项标记 deferred 并记录
	// 出口原因，绝不让排队消息静默消失。
	ids := ev.QueuedIDs
	if len(ids) == 0 {
		for _, q := range v.Queue {
			if q.Status == QueuedWaiting {
				ids = append(ids, q.ID)
			}
		}
	}
	for _, id := range ids {
		idx := v.findQueued(id)
		if idx < 0 {
			continue
		}
		cur := &v.Queue[idx]
		if cur.Status == QueuedWaiting {
			cur.Status = QueuedDeferred
			ps.upsertQueued(*cur)
		}
	}
	if ev.Reason != "" && v.DeferredReason != ev.Reason {
		v.DeferredReason = ev.Reason
		ps.markMeta()
	}
	return nil
}

func (r *Reducer) evictResolvedQueue(v *TurnView, ps *patchSet) error {
	for len(v.Queue) >= r.cfg.MaxQueue {
		idx := -1
		for i, q := range v.Queue {
			if q.Status == QueuedConsumed || q.Status == QueuedCleared {
				idx = i
				break
			}
		}
		if idx < 0 {
			return fmt.Errorf("%w: 队列总量 %d 且无已收口项可淘汰", ErrCapacity, len(v.Queue))
		}
		removed := v.Queue[idx]
		v.Queue = append(v.Queue[:idx], v.Queue[idx+1:]...)
		ps.add(Patch{Op: PatchRemove, Entity: EntityQueued, ID: removed.ID})
	}
	return nil
}
