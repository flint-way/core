package presenter

import "time"

// StepStatus 与 core 任务清单状态字符串对齐，另加 skipped
// （打断/改道时未执行步骤的诚实状态，不冒充 done）。
type StepStatus string

const (
	StepPending    StepStatus = "pending"
	StepInProgress StepStatus = "in_progress"
	StepDone       StepStatus = "done"
	StepFailed     StepStatus = "failed"
	StepSkipped    StepStatus = "skipped"
)

// StepNode 是步骤树的一个节点。ParentID 为空表示根节点；
// 父节点尚未到达或已被清理时 ParentMissing 为真，节点按根
// 渲染但状态保留（悬空降级，不丢步骤）。
type StepNode struct {
	ID            string     `json:"id"`
	ParentID      string     `json:"parent_id,omitempty"`
	ParentMissing bool       `json:"parent_missing,omitempty"`
	Title         string     `json:"title"`
	Status        StepStatus `json:"status"`
	DetailRef     Ref        `json:"detail_ref,omitempty"`
	UpdatedAt     time.Time  `json:"updated_at,omitempty"`
}

// RootSteps 返回根层步骤（无父，或父悬空降级为根），保持
// 插入顺序。
func (v TurnView) RootSteps() []StepNode {
	ids := make(map[string]bool, len(v.Steps))
	for _, s := range v.Steps {
		ids[s.ID] = true
	}
	var out []StepNode
	for _, s := range v.Steps {
		if s.ParentID == "" || !ids[s.ParentID] {
			out = append(out, s)
		}
	}
	return out
}

// ChildSteps 返回某节点的直接子步骤，保持插入顺序。
func (v TurnView) ChildSteps(parentID string) []StepNode {
	var out []StepNode
	for _, s := range v.Steps {
		if s.ParentID == parentID {
			out = append(out, s)
		}
	}
	return out
}

// StepProgress 汇总步骤完成度，供端侧进度文案（x/y）使用，
// 口径三端一致：done 计完成，skipped 不计入总数。
func (v TurnView) StepProgress() (done, total int) {
	for _, s := range v.Steps {
		if s.Status == StepSkipped {
			continue
		}
		total++
		if s.Status == StepDone {
			done++
		}
	}
	return done, total
}

func (v *TurnView) findStep(id string) int {
	for i := range v.Steps {
		if v.Steps[i].ID == id {
			return i
		}
	}
	return -1
}

// refreshStepParents 重算 ParentMissing：父到达后自动解除
// 降级，父被移除后自动降级。返回状态变化的节点 ID。
func (v *TurnView) refreshStepParents() []string {
	ids := make(map[string]bool, len(v.Steps))
	for _, s := range v.Steps {
		ids[s.ID] = true
	}
	var changed []string
	for i := range v.Steps {
		missing := v.Steps[i].ParentID != "" && !ids[v.Steps[i].ParentID]
		if v.Steps[i].ParentMissing != missing {
			v.Steps[i].ParentMissing = missing
			changed = append(changed, v.Steps[i].ID)
		}
	}
	return changed
}
