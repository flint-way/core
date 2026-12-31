package presenter

import "time"

// RefResolver 判断一份引用指向的原始内容是否仍存在。
// 清理策略与快照解耦：存储层实现它，快照只负责降级标记。
type RefResolver func(ref Ref) bool

// eachRef 遍历快照内全部引用（可写指针），供悬空标记/墓碑
// 抹除/引用清单共用同一遍历口径，避免漏掉某个角落的引用。
func (s *TurnViewSnapshot) eachRef(fn func(*Ref)) {
	fn(&s.UserRef)
	fn(&s.AssistantRef)
	fn(&s.Reasoning.Ref)
	for i := range s.Approvals {
		fn(&s.Approvals[i].ArgsRef)
	}
	for i := range s.Queue {
		fn(&s.Queue[i].Ref)
		for j := range s.Queue[i].AttachmentRefs {
			fn(&s.Queue[i].AttachmentRefs[j])
		}
	}
	for i := range s.Steps {
		fn(&s.Steps[i].DetailRef)
	}
	for i := range s.Errors {
		fn(&s.Errors[i].DetailRef)
	}
}

// ReferencedIDs 返回快照引用的全部内容 ID（去重、保序）。
// 清理策略删除正文前先查它：被快照引用的内容要么保留，
// 要么删除后给快照留墓碑，不许删完不通知。
func (s TurnViewSnapshot) ReferencedIDs() []string {
	seen := make(map[string]bool)
	var out []string
	s.eachRef(func(r *Ref) {
		if r.ID != "" && !seen[r.ID] {
			seen[r.ID] = true
			out = append(out, r.ID)
		}
	})
	return out
}

// MarkDanglingRefs 按 resolver 标记悬空引用：原始内容已删除
// 的引用置 Missing 并清空预览，端侧渲染「原始内容已删除」
// 占位；步骤状态、审批结局等语义结构完整保留。返回悬空数。
func (s *TurnViewSnapshot) MarkDanglingRefs(resolve RefResolver) int {
	if resolve == nil {
		return 0
	}
	dangling := 0
	s.eachRef(func(r *Ref) {
		if r.ID == "" || r.Missing {
			return
		}
		if !resolve(*r) {
			r.Missing = true
			r.Preview = ""
			dangling++
		}
	})
	// 步骤父节点悬空同理降级（父不在快照内）。
	ids := make(map[string]bool, len(s.Steps))
	for _, st := range s.Steps {
		ids[st.ID] = true
	}
	for i := range s.Steps {
		if s.Steps[i].ParentID != "" && !ids[s.Steps[i].ParentID] {
			s.Steps[i].ParentMissing = true
		}
	}
	return dangling
}

// MarkTombstone 把快照转为墓碑：抹除全部引用预览与人话摘要中
// 可能含有的内容片段，只保留 ID、状态与结构。原始内容被
// 清理策略删除时调用，历史渲染走悬空占位而非报错或空白。
func (s *TurnViewSnapshot) MarkTombstone(at time.Time) {
	s.Tombstone = true
	s.DeletedAt = at
	s.eachRef(func(r *Ref) {
		if r.ID != "" {
			r.Missing = true
			r.Preview = ""
		}
	})
	for i := range s.Approvals {
		s.Approvals[i].Summary = ""
	}
	for i := range s.Errors {
		s.Errors[i].Suggestion = ""
	}
}
