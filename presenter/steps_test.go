package presenter

import "testing"

func stepEvent(id, parent, title string, status StepStatus, sec int) Event {
	return Event{
		Kind: EventStepUpsert, At: at(sec),
		StepNode: &StepNode{ID: id, ParentID: parent, Title: title, Status: status},
	}
}

func TestStepTreeIncremental(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	v, _ = mustApply(t, r, v, stepEvent("s1", "", "调研", StepInProgress, 1))
	v, _ = mustApply(t, r, v, stepEvent("s1.1", "s1", "查文档", StepDone, 2))
	v, _ = mustApply(t, r, v, stepEvent("s1.2", "s1", "查源码", StepPending, 3))
	v, _ = mustApply(t, r, v, stepEvent("s2", "", "实现", StepPending, 4))

	roots := v.RootSteps()
	if len(roots) != 2 || roots[0].ID != "s1" || roots[1].ID != "s2" {
		t.Fatalf("根步骤应为 s1/s2, got %+v", roots)
	}
	children := v.ChildSteps("s1")
	if len(children) != 2 {
		t.Fatalf("s1 应有 2 子步骤, got %d", len(children))
	}
	done, total := v.StepProgress()
	if done != 1 || total != 4 {
		t.Fatalf("进度应为 1/4, got %d/%d", done, total)
	}

	// 状态增量更新只发一条补丁。
	v, patches := mustApply(t, r, v, Event{
		Kind: EventStepStatus, At: at(5), StepID: "s1.2", StepStatus: StepDone,
	})
	if len(patches) != 1 || patches[0].Entity != EntityStep || patches[0].ID != "s1.2" {
		t.Fatalf("状态更新应一条 step 补丁, got %+v", patches)
	}
	done, _ = v.StepProgress()
	if done != 2 {
		t.Fatalf("进度应为 2, got %d", done)
	}
}

func TestStepParentDanglingDegrades(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	// 子先于父到达：悬空降级为根，状态保留。
	v, _ = mustApply(t, r, v, stepEvent("c1", "p1", "子步骤", StepDone, 1))
	if !v.Steps[0].ParentMissing {
		t.Fatal("父未到达应标记 ParentMissing")
	}
	if roots := v.RootSteps(); len(roots) != 1 || roots[0].ID != "c1" {
		t.Fatalf("悬空子步骤应按根渲染, got %+v", roots)
	}
	// 父到达后自动解除降级。
	v, _ = mustApply(t, r, v, stepEvent("p1", "", "父步骤", StepInProgress, 2))
	idx := v.findStep("c1")
	if v.Steps[idx].ParentMissing {
		t.Fatal("父到达后应解除 ParentMissing")
	}
	if v.Steps[idx].Status != StepDone {
		t.Fatal("降级期间步骤状态应保留")
	}
	// 父被移除：子再次降级但不连带删除。
	v, patches := mustApply(t, r, v, Event{Kind: EventStepRemoved, At: at(3), StepID: "p1"})
	if len(v.Steps) != 1 || v.Steps[0].ID != "c1" || !v.Steps[0].ParentMissing {
		t.Fatalf("父移除后子应降级保留, got %+v", v.Steps)
	}
	var removes int
	for _, p := range patches {
		if p.Op == PatchRemove {
			removes++
		}
	}
	if removes != 1 {
		t.Fatalf("应只有一条 remove 补丁, got %d", removes)
	}
}

// 全量清单 diff：只有净变化发补丁（端侧不整树重绘）。
func TestStepsSnapshotDiff(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	snap := func(sec int, nodes ...StepNode) Event {
		return Event{Kind: EventStepsSnapshot, At: at(sec), StepNodes: nodes}
	}
	// core update_steps 无 ID：位置派生。
	v, patches := mustApply(t, r, v, snap(1,
		StepNode{Title: "调研", Status: StepDone},
		StepNode{Title: "实现", Status: StepInProgress},
		StepNode{Title: "验证", Status: StepPending},
	))
	if len(patches) != 3 || v.Steps[0].ID != "step-0" {
		t.Fatalf("首次全量应 3 条补丁且派生 ID, got %d %+v", len(patches), v.Steps)
	}
	// 相同清单重发：零补丁、Revision 不变。
	rev := v.Revision
	v, patches = mustApply(t, r, v, snap(2,
		StepNode{Title: "调研", Status: StepDone},
		StepNode{Title: "实现", Status: StepInProgress},
		StepNode{Title: "验证", Status: StepPending},
	))
	if len(patches) != 0 || v.Revision != rev {
		t.Fatalf("相同清单应零补丁, got %d patches rev %d->%d", len(patches), rev, v.Revision)
	}
	// 一步状态变化：一条补丁。
	v, patches = mustApply(t, r, v, snap(3,
		StepNode{Title: "调研", Status: StepDone},
		StepNode{Title: "实现", Status: StepDone},
		StepNode{Title: "验证", Status: StepInProgress},
	))
	if len(patches) != 2 {
		t.Fatalf("两步变化应 2 条补丁, got %d", len(patches))
	}
	// 清单缩短：尾部节点 remove。
	v, patches = mustApply(t, r, v, snap(4,
		StepNode{Title: "调研", Status: StepDone},
		StepNode{Title: "实现", Status: StepDone},
	))
	if len(v.Steps) != 2 || len(patches) != 1 || patches[0].Op != PatchRemove {
		t.Fatalf("缩短清单应 remove 尾部, got steps=%d patches=%+v", len(v.Steps), patches)
	}
	// 非法状态归一 pending。
	v, _ = mustApply(t, r, v, snap(5,
		StepNode{Title: "调研", Status: StepStatus("bogus")},
	))
	if v.Steps[0].Status != StepPending {
		t.Fatalf("非法状态应归一 pending, got %s", v.Steps[0].Status)
	}
}
