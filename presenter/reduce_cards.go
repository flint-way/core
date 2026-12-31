package presenter

import "fmt"

// 错误卡/反问卡归约。

func (r *Reducer) applyErrorRaised(v *TurnView, ev Event, ps *patchSet) error {
	in := *ev.Error
	if in.Category == "" {
		in.Category = ErrCatUnknown
	}
	in.DetailRef.Preview = capPreview(in.DetailRef.Preview, r.cfg.PreviewRunes)
	if in.RaisedAt.IsZero() {
		in.RaisedAt = ev.At
	}
	if idx := v.findError(in.ID); idx >= 0 {
		cur := &v.Errors[idx]
		if cur.Status != ErrorActive {
			return nil // 已重试/关闭的错误卡不复活
		}
		in.Status = ErrorActive
		in.RaisedAt = cur.RaisedAt
		if *cur != in {
			*cur = in
			ps.upsertError(in)
		}
		return nil
	}
	if len(v.Errors) >= r.cfg.MaxErrors {
		// 淘汰最旧的已处理错误卡；全活跃则显式报错，
		// 失败信息不许静默丢弃。
		idx := -1
		for i, e := range v.Errors {
			if e.Status != ErrorActive {
				idx = i
				break
			}
		}
		if idx < 0 {
			return fmt.Errorf("%w: 活跃错误卡 %d", ErrCapacity, len(v.Errors))
		}
		removed := v.Errors[idx]
		v.Errors = append(v.Errors[:idx], v.Errors[idx+1:]...)
		ps.add(Patch{Op: PatchRemove, Entity: EntityError, ID: removed.ID})
	}
	in.Status = ErrorActive
	v.Errors = append(v.Errors, in)
	ps.upsertError(in)
	return nil
}

func (r *Reducer) applyErrorResolved(v *TurnView, ev Event, ps *patchSet) error {
	idx := v.findError(ev.ErrorID)
	if idx < 0 {
		return nil // 未知错误卡的收口事件：无状态可改，幂等忽略
	}
	cur := &v.Errors[idx]
	if cur.Status != ErrorActive {
		return nil
	}
	cur.Status = ev.ErrorStatus
	cur.ResolvedAt = ev.At
	ps.upsertError(*cur)
	return nil
}

func (r *Reducer) applyAskRequested(v *TurnView, ev Event, ps *patchSet) error {
	in := *ev.Ask
	if idx := v.findAsk(in.ID); idx >= 0 {
		return nil // 重复产生幂等；已回答/取消的不复活
	}
	pending := 0
	for _, a := range v.Asks {
		if a.Status == AskPending {
			pending++
		}
	}
	if len(v.Asks) >= r.cfg.MaxAsks && pending >= r.cfg.MaxAsks {
		return fmt.Errorf("%w: 待回答反问 %d", ErrCapacity, pending)
	}
	in.Status = AskPending
	in.Answers = nil
	in.Questions = append([]AskQuestion(nil), in.Questions...)
	for i := range in.Questions {
		if in.Questions[i].ID == "" {
			in.Questions[i].ID = fmt.Sprintf("q%d", i)
		}
		in.Questions[i].Options = append([]string(nil), in.Questions[i].Options...)
	}
	if in.AskedAt.IsZero() {
		in.AskedAt = ev.At
	}
	v.Asks = append(v.Asks, in)
	ps.upsertAsk(in)
	return nil
}

func (r *Reducer) applyAskResolved(v *TurnView, ev Event, ps *patchSet) error {
	idx := v.findAsk(ev.AskID)
	if idx < 0 {
		// 乱序：回答先于提问到达，留已收口墓碑防复活。
		stub := AskCard{ID: ev.AskID, Status: ev.AskStatus, AnsweredAt: ev.At}
		if ev.Answers != nil {
			stub.Answers = make(map[string]string, len(ev.Answers))
			for k, val := range ev.Answers {
				stub.Answers[k] = val
			}
		}
		v.Asks = append(v.Asks, stub)
		ps.upsertAsk(stub)
		return nil
	}
	cur := &v.Asks[idx]
	if cur.Status != AskPending {
		return nil
	}
	cur.Status = ev.AskStatus
	cur.AnsweredAt = ev.At
	if ev.Answers != nil {
		cur.Answers = make(map[string]string, len(ev.Answers))
		for k, val := range ev.Answers {
			cur.Answers[k] = val
		}
	}
	ps.upsertAsk(*cur)
	return nil
}
