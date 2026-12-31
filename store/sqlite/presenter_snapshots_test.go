package sqlite

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/flint-way/core/presenter"
)

func testSnapshot(turnID, sessionID string) presenter.TurnViewSnapshot {
	now := time.Date(2026, 12, 31, 8, 0, 0, 0, time.UTC)
	return presenter.TurnViewSnapshot{
		SchemaVersion: presenter.CurrentSchemaVersion,
		SessionID:     sessionID,
		TurnID:        turnID,
		RunID:         turnID,
		Revision:      7,
		Phase:         presenter.PhaseIdle,
		Outcome:       presenter.OutcomeCompleted,
		UserRef:       presenter.Ref{Kind: presenter.RefMessage, ID: turnID + ":user", Preview: "你好", SizeBytes: 6},
		AssistantRef:  presenter.Ref{Kind: presenter.RefMessage, ID: turnID + ":assistant", Preview: "好", SizeBytes: 3},
		Approvals: []presenter.PendingApproval{{
			ID: "c1", Kind: presenter.ApprovalTool, ToolName: "write_file",
			Title: "需要批准：write_file", Status: presenter.ApprovalApproved,
		}},
		Queue: []presenter.QueuedItem{{
			ID: "q-1", Mode: presenter.InputFollowUp, Status: presenter.QueuedDeferred,
			Ref: presenter.Ref{Kind: presenter.RefMessage, ID: "q-1:message", Preview: "稍后"},
		}},
		StartedAt:  now,
		FinishedAt: now.Add(time.Minute),
	}
}

func TestPresenterSnapshotSaveLoadListDelete(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	snaps := st.PresenterSnapshots()

	if _, found, err := snaps.Load(ctx, "missing"); err != nil || found {
		t.Fatalf("missing load found=%v err=%v", found, err)
	}
	if err := snaps.SaveWithBodyBytes(ctx, testSnapshot("run-2", "s1"), 1000); err != nil {
		t.Fatal(err)
	}
	if err := snaps.Save(ctx, testSnapshot("run-1", "s1")); err != nil {
		t.Fatal(err)
	}
	loaded, found, err := snaps.Load(ctx, "run-2")
	if err != nil || !found {
		t.Fatalf("load found=%v err=%v", found, err)
	}
	if loaded.Outcome != presenter.OutcomeCompleted || len(loaded.Approvals) != 1 ||
		len(loaded.Queue) != 1 || loaded.Queue[0].Status != presenter.QueuedDeferred {
		t.Fatalf("loaded %+v", loaded)
	}
	list, err := snaps.List(ctx, "s1")
	if err != nil || len(list) != 2 {
		t.Fatalf("list %d err=%v", len(list), err)
	}
	// Bundle 装配同一存储。
	if st.Bundle().Presenter == nil {
		t.Fatal("Bundle.Presenter nil")
	}
	if err := snaps.Delete(ctx, "run-1"); err != nil {
		t.Fatal(err)
	}
	if err := snaps.Delete(ctx, "run-1"); err != nil {
		t.Fatalf("delete idempotent: %v", err)
	}
	if _, found, _ := snaps.Load(ctx, "run-1"); found {
		t.Fatal("deleted snapshot still loadable")
	}
}

func TestPresenterSnapshotDegradedAndCorrupt(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	snaps := st.PresenterSnapshots()

	// 高版本快照：只读降级读入，禁止回写覆盖。
	future := `{"schema_version":99,"turn_id":"run-future","session_id":"s1","outcome":"completed","future_field":{"x":1}}`
	if _, err := st.db.Exec(`INSERT INTO turn_view_snapshots
		(turn_id, session_id, schema_version, snapshot_json, updated_at)
		VALUES ('run-future','s1',99,?, '2026-12-31T00:00:00Z')`, future); err != nil {
		t.Fatal(err)
	}
	loaded, found, err := snaps.Load(ctx, "run-future")
	if err != nil || !found || !loaded.Degraded {
		t.Fatalf("degraded load found=%v degraded=%v err=%v", found, loaded.Degraded, err)
	}
	if err := snaps.Save(ctx, loaded); !errors.Is(err, presenter.ErrInvalidSnapshot) {
		t.Fatalf("degraded rewrite err = %v", err)
	}
	if err := snaps.TombstoneSnapshot(ctx, "run-future", time.Now()); !errors.Is(err, presenter.ErrInvalidSnapshot) {
		t.Fatalf("degraded tombstone err = %v", err)
	}

	// 损坏 JSON：显式报错，不返回半成品。
	if _, err := st.db.Exec(`INSERT INTO turn_view_snapshots
		(turn_id, session_id, schema_version, snapshot_json, updated_at)
		VALUES ('run-bad','s1',1,'{oops', '2026-12-31T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := snaps.Load(ctx, "run-bad"); !errors.Is(err, presenter.ErrInvalidSnapshot) {
		t.Fatalf("corrupt load err = %v", err)
	}
}

func TestPresenterSnapshotBudgetAndVolume(t *testing.T) {
	st, err := Open(":memory:", WithPresenterMaxBytes(1000))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	snaps := st.PresenterSnapshots()

	// 预览撑大快照：预算内瘦身落盘（预览被抹、结构保留）。
	big := testSnapshot("run-big", "s1")
	big.AssistantRef.Preview = strings.Repeat("长", 400)
	if err := snaps.SaveWithBodyBytes(ctx, big, 10); err != nil {
		t.Fatalf("slim save: %v", err)
	}
	loaded, found, err := snaps.Load(ctx, "run-big")
	if err != nil || !found {
		t.Fatalf("load found=%v err=%v", found, err)
	}
	if loaded.AssistantRef.Preview != "" || loaded.AssistantRef.ID == "" {
		t.Fatalf("slimmed ref %+v", loaded.AssistantRef)
	}

	// 瘦身后仍超预算：叫停报错且不落盘。
	st2, err := Open(":memory:", WithPresenterMaxBytes(50))
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	err = st2.PresenterSnapshots().Save(ctx, testSnapshot("run-huge", "s1"))
	if !errors.Is(err, presenter.ErrSnapshotTooLarge) {
		t.Fatalf("too large err = %v", err)
	}
	if _, found, _ := st2.PresenterSnapshots().Load(ctx, "run-huge"); found {
		t.Fatal("oversized snapshot must not be saved")
	}

	// 体积叫停统计：正文很小、快照相对大 => 平均比超线。
	vol, err := snaps.SessionVolume(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if vol.Snapshots != 1 || vol.BodyBytes != 10 || !vol.OverStopLine {
		t.Fatalf("volume %+v", vol)
	}
}

func TestPresenterSnapshotTombstoneAndDangling(t *testing.T) {
	resolver := func(ref presenter.Ref) bool {
		return !strings.HasSuffix(ref.ID, ":assistant")
	}
	st, err := Open(":memory:", WithPresenterRefResolver(resolver))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	snaps := st.PresenterSnapshots()

	if err := snaps.Save(ctx, testSnapshot("run-1", "s1")); err != nil {
		t.Fatal(err)
	}
	// 悬空降级：assistant 原文已删 -> Missing + 占位，结构保留。
	loaded, _, err := snaps.Load(ctx, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.AssistantRef.Missing || loaded.AssistantRef.DisplayPreview() != presenter.DanglingPlaceholder {
		t.Fatalf("dangling ref %+v", loaded.AssistantRef)
	}
	if loaded.UserRef.Missing {
		t.Fatalf("user ref should exist %+v", loaded.UserRef)
	}

	// 墓碑：预览全抹、状态保留；不存在显式报错。
	if err := snaps.TombstoneSnapshot(ctx, "nope", time.Now()); !errors.Is(err, presenter.ErrInvalidSnapshot) {
		t.Fatalf("tombstone missing err = %v", err)
	}
	at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := snaps.TombstoneSnapshot(ctx, "run-1", at); err != nil {
		t.Fatal(err)
	}
	loaded, _, err = snaps.Load(ctx, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.Tombstone || !loaded.DeletedAt.Equal(at) || loaded.UserRef.Preview != "" ||
		len(loaded.Approvals) != 1 || loaded.Approvals[0].Status != presenter.ApprovalApproved {
		t.Fatalf("tombstone %+v", loaded)
	}
}
