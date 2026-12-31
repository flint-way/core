package presenter

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// buildFinishedView 构造一轮完整语义：审批/排队/步骤/错误/反问/引用。
func buildFinishedView(t *testing.T) TurnView {
	t.Helper()
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	events := []Event{
		{Kind: EventTurnStarted, At: at(0), RunID: "run1"},
		{Kind: EventContentRef, At: at(0), RefRole: RefRoleUser,
			Ref: &Ref{Kind: RefMessage, ID: "msg-user", Preview: "帮我改文件"}},
		approvalEvent("a1", 1),
		queuedEvent("q1", InputFollowUp, 2),
		stepEvent("s1", "", "调研", StepDone, 3),
		stepEvent("s2", "", "实现", StepDone, 4),
		errorEvent("e1", 5),
		askEvent("k1", 6),
	}
	v, _, err := r.ApplyAll(v, events...)
	if err != nil {
		t.Fatalf("构造视图失败: %v", err)
	}
	v, _, err = r.ApplyAction(v, Action{Kind: ActionApprove, TargetID: "a1", Remember: true, At: at(7)})
	if err != nil {
		t.Fatalf("批准失败: %v", err)
	}
	v, _, err = r.ApplyAction(v, Action{
		Kind: ActionAnswerAsk, TargetID: "k1", At: at(8),
		Answers: map[string]string{"q0": "A", "q1": "小"},
	})
	if err != nil {
		t.Fatalf("回答失败: %v", err)
	}
	v, _ = mustApply(t, r, v, Event{
		Kind: EventQueueDeferred, At: at(9), Reason: "completed", QueuedIDs: []string{"q1"},
	})
	v, _ = mustApply(t, r, v, Event{Kind: EventTurnFinished, At: at(10), Outcome: OutcomeCompleted})
	return v
}

func TestSnapshotRoundTrip(t *testing.T) {
	v := buildFinishedView(t)
	snap := Snapshot(v)
	if snap.SchemaVersion != CurrentSchemaVersion {
		t.Fatalf("schema_version 应为 %d, got %d", CurrentSchemaVersion, snap.SchemaVersion)
	}
	data, err := EncodeSnapshot(snap)
	if err != nil {
		t.Fatalf("编码失败: %v", err)
	}
	if !strings.Contains(string(data), `"schema_version":1`) {
		t.Fatalf("落盘 JSON 应带 schema_version, got %s", data)
	}
	back, err := DecodeSnapshot(data)
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if back.Degraded {
		t.Fatal("当前版本快照不应标记降级")
	}
	restored := back.Restore(RestoreOptions{})
	if restored.Outcome != OutcomeCompleted || restored.TurnID != "turn1" {
		t.Fatalf("恢复结局/ID 不符, got %+v", restored)
	}
	if len(restored.Approvals) != 1 || restored.Approvals[0].Status != ApprovalApproved {
		t.Fatalf("审批结局应保留, got %+v", restored.Approvals)
	}
	if len(restored.DeferredQueue()) != 1 {
		t.Fatalf("deferred 队列应保留, got %+v", restored.Queue)
	}
	done, total := restored.StepProgress()
	if done != 2 || total != 2 {
		t.Fatalf("步骤进度应保留 2/2, got %d/%d", done, total)
	}
	if restored.Asks[0].Answers["q0"] != "A" {
		t.Fatal("反问答案应保留")
	}
	// 引用制：快照 JSON 不应含正文，只有引用 ID+预览。
	if !strings.Contains(string(data), "msg-user") {
		t.Fatal("快照应带引用 ID")
	}
}

// 旧版快照（无 schema_version、缺字段）：只读降级读入不报错。
func TestSnapshotOldVersionDegrades(t *testing.T) {
	old := []byte(`{
		"turn_id":"turn-old",
		"approvals":[{"id":"a1","kind":"tool","title":"写文件"}],
		"steps":[{"id":"s1","title":"调研","status":"done"}],
		"future_field":{"x":1}
	}`)
	snap, err := DecodeSnapshot(old)
	if err != nil {
		t.Fatalf("旧版快照应降级读入, got %v", err)
	}
	if snap.Outcome != OutcomeCompleted || snap.Phase != PhaseIdle {
		t.Fatalf("缺失字段应取默认, got outcome=%s phase=%s", snap.Outcome, snap.Phase)
	}
	if snap.Approvals[0].Status != ApprovalCancelled {
		t.Fatalf("无结局记录的审批应降级 cancelled, got %s", snap.Approvals[0].Status)
	}
	if snap.Steps[0].Status != StepDone {
		t.Fatal("步骤状态应保留")
	}
}

// 未来版本快照：未知字段忽略、Degraded 置位、禁止回写。
func TestSnapshotFutureVersionDegrades(t *testing.T) {
	future := []byte(`{
		"schema_version":99,"turn_id":"turn-future","outcome":"completed",
		"hologram":{"enabled":true},
		"steps":[{"id":"s1","title":"调研","status":"done","glow":true}]
	}`)
	snap, err := DecodeSnapshot(future)
	if err != nil {
		t.Fatalf("未来版快照应降级读入, got %v", err)
	}
	if !snap.Degraded {
		t.Fatal("未来版应标记 Degraded")
	}
	if len(snap.Steps) != 1 || snap.Steps[0].Status != StepDone {
		t.Fatal("已知字段应照读")
	}
	if _, err := EncodeSnapshot(snap); !errors.Is(err, ErrInvalidSnapshot) {
		t.Fatalf("降级快照回写应被拒绝, got %v", err)
	}
}

func TestSnapshotInvalidFailsVisibly(t *testing.T) {
	for _, data := range [][]byte{
		[]byte(`{broken`),
		[]byte(`{"schema_version":-1,"turn_id":"x"}`),
		[]byte(`{"schema_version":1}`), // 缺 turn_id
	} {
		if _, err := DecodeSnapshot(data); !errors.Is(err, ErrInvalidSnapshot) {
			t.Fatalf("无效快照应 ErrInvalidSnapshot, data=%s err=%v", data, err)
		}
	}
}

// 引用悬空：占位降级 + 步骤状态保留。
func TestSnapshotDanglingRefs(t *testing.T) {
	snap := Snapshot(buildFinishedView(t))
	ids := snap.ReferencedIDs()
	if len(ids) == 0 {
		t.Fatal("应有引用 ID 清单供清理策略感知")
	}
	// 模拟正文已被清理：全部引用悬空。
	n := snap.MarkDanglingRefs(func(Ref) bool { return false })
	if n == 0 {
		t.Fatal("应标记悬空引用")
	}
	if snap.UserRef.DisplayPreview() != DanglingPlaceholder {
		t.Fatalf("悬空预览应为占位文案, got %q", snap.UserRef.DisplayPreview())
	}
	if snap.Steps[0].Status != StepDone {
		t.Fatal("悬空降级应保留步骤状态")
	}
	// 部分悬空：只标记 resolver 否定的。
	snap2 := Snapshot(buildFinishedView(t))
	n = snap2.MarkDanglingRefs(func(ref Ref) bool { return ref.ID != "msg-user" })
	if n != 1 || !snap2.UserRef.Missing || snap2.Approvals[0].ArgsRef.Missing {
		t.Fatalf("应只悬空 msg-user, n=%d snap=%+v", n, snap2.UserRef)
	}
}

// 墓碑：抹预览与摘要，保留结构状态。
func TestSnapshotTombstone(t *testing.T) {
	snap := Snapshot(buildFinishedView(t))
	snap.MarkTombstone(at(100))
	if !snap.Tombstone || snap.DeletedAt != at(100) {
		t.Fatal("墓碑标记应落定")
	}
	if snap.UserRef.Preview != "" || !snap.UserRef.Missing {
		t.Fatal("墓碑应抹引用预览并标记悬空")
	}
	if snap.Approvals[0].Summary != "" || snap.Approvals[0].Status != ApprovalApproved {
		t.Fatal("墓碑应抹摘要但保留结局")
	}
	if snap.Steps[0].Title != "调研" || snap.Steps[0].Status != StepDone {
		t.Fatal("墓碑应保留步骤结构")
	}
}

// 重启恢复：待处理审批默认取消收口，不假装可批准。
func TestRestoreCancelsPendingOnRestart(t *testing.T) {
	r := DefaultReducer()
	v := NewTurnView("s1", "turn1")
	v, _ = mustApply(t, r, v, approvalEvent("a1", 1))
	v, _ = mustApply(t, r, v, askEvent("k1", 2))
	snap := Snapshot(v)

	restored := snap.Restore(RestoreOptions{Now: at(50)})
	if restored.Approvals[0].Status != ApprovalCancelled {
		t.Fatalf("重启恢复应取消待处理审批, got %s", restored.Approvals[0].Status)
	}
	if !strings.Contains(restored.Approvals[0].Reason, "重启恢复") {
		t.Fatalf("取消原因应注明重启恢复, got %q", restored.Approvals[0].Reason)
	}
	if restored.Asks[0].Status != AskCancelled {
		t.Fatal("重启恢复应取消待回答反问")
	}
	// 显式确认可执行时才保留。
	kept := snap.Restore(RestoreOptions{KeepPendingApprovals: true})
	if kept.Approvals[0].Status != ApprovalPending {
		t.Fatal("KeepPendingApprovals 应保留待处理")
	}
}

func TestVolumeStopLineAndSlim(t *testing.T) {
	snap := Snapshot(buildFinishedView(t))
	// 正文很大：比例低，不叫停。
	rep, err := MeasureVolume(snap, 1<<20)
	if err != nil || rep.OverStopLine {
		t.Fatalf("大正文不应叫停, rep=%+v err=%v", rep, err)
	}
	// 正文极小：快照占比超 2 倍叫停。
	rep, err = MeasureVolume(snap, 10)
	if err != nil || !rep.OverStopLine || rep.Ratio <= StopLineRatio {
		t.Fatalf("应触发叫停线, rep=%+v err=%v", rep, err)
	}
	// 会话平均口径。
	sv, err := MeasureSessionVolume(
		[]TurnViewSnapshot{snap, snap}, []int{1 << 20, 1 << 20})
	if err != nil || sv.OverStopLine || sv.Snapshots != 2 {
		t.Fatalf("会话体积汇总不符, sv=%+v err=%v", sv, err)
	}
	// 瘦身确实变小且语义不变。
	slim := Slim(snap)
	repSlim, _ := MeasureVolume(slim, 0)
	if repSlim.SnapshotBytes >= rep.SnapshotBytes {
		t.Fatalf("瘦身后应更小, %d >= %d", repSlim.SnapshotBytes, rep.SnapshotBytes)
	}
	if slim.Approvals[0].Status != ApprovalApproved || slim.Steps[0].Status != StepDone {
		t.Fatal("瘦身不得改变语义状态")
	}
	if snap.Approvals[0].Summary == "" {
		t.Fatal("Slim 不得修改原快照")
	}
	// 预算编码：预算内直出、瘦身后达标、仍超显式叫停。
	if _, err := EncodeWithBudget(snap, 1<<20); err != nil {
		t.Fatalf("宽松预算应成功: %v", err)
	}
	if _, err := EncodeWithBudget(snap, repSlim.SnapshotBytes); err != nil {
		t.Fatalf("瘦身后达标应成功: %v", err)
	}
	if _, err := EncodeWithBudget(snap, 16); !errors.Is(err, ErrSnapshotTooLarge) {
		t.Fatalf("极小预算应 ErrSnapshotTooLarge, got %v", err)
	}
}

func TestMemoryStore(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	snap := Snapshot(buildFinishedView(t))
	if err := store.Save(ctx, snap); err != nil {
		t.Fatalf("保存失败: %v", err)
	}
	loaded, found, err := store.Load(ctx, "turn1")
	if err != nil || !found || loaded.TurnID != "turn1" {
		t.Fatalf("读取失败 found=%v err=%v", found, err)
	}
	// 拷贝隔离：改 loaded 不影响存储。
	loaded.Steps[0].Title = "篡改"
	again, _, _ := store.Load(ctx, "turn1")
	if again.Steps[0].Title == "篡改" {
		t.Fatal("存储应深拷贝隔离")
	}
	if _, found, _ := store.Load(ctx, "nope"); found {
		t.Fatal("不存在应 found=false")
	}
	list, err := store.List(ctx, "s1")
	if err != nil || len(list) != 1 {
		t.Fatalf("按会话列出失败 list=%d err=%v", len(list), err)
	}
	// 墓碑接口。
	if err := store.TombstoneSnapshot(ctx, "turn1", at(100)); err != nil {
		t.Fatalf("留墓碑失败: %v", err)
	}
	loaded, _, _ = store.Load(ctx, "turn1")
	if !loaded.Tombstone {
		t.Fatal("墓碑应落盘")
	}
	if err := store.TombstoneSnapshot(ctx, "nope", at(100)); err == nil {
		t.Fatal("给不存在快照留墓碑应报错")
	}
	// 降级快照禁止回写。
	degraded := snap
	degraded.Degraded = true
	if err := store.Save(ctx, degraded); !errors.Is(err, ErrInvalidSnapshot) {
		t.Fatalf("降级回写应拒绝, got %v", err)
	}
	if err := store.Delete(ctx, "turn1"); err != nil {
		t.Fatalf("删除失败: %v", err)
	}
	if _, found, _ := store.Load(ctx, "turn1"); found {
		t.Fatal("删除后不应存在")
	}
}
