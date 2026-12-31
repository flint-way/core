package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/flint-way/core/presenter"
	"github.com/flint-way/core/store/sqlite"
)

type presenterUpdates struct {
	mu   sync.Mutex
	list []PresenterUpdate
}

func (c *presenterUpdates) add(u PresenterUpdate) {
	c.mu.Lock()
	c.list = append(c.list, u)
	c.mu.Unlock()
}

func (c *presenterUpdates) all() []PresenterUpdate {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]PresenterUpdate(nil), c.list...)
}

func (c *presenterUpdates) lastSnapshot() *presenter.TurnViewSnapshot {
	for _, u := range c.all() {
		if u.Snapshot != nil {
			s := *u.Snapshot
			return &s
		}
	}
	return nil
}

// 完整一轮：Reset 全量 -> Patch 增量 -> Snapshot 落盘，
// 且同一更新同步出现在事件总线 EventPresenter 上。
func TestPresenterRunCompletedAndSnapshotSaved(t *testing.T) {
	llm := &scriptedLLM{}
	a := newScriptedAgent(t, llm)
	store := presenter.NewMemoryStore()
	updates := &presenterUpdates{}
	a.EnablePresenter(PresenterConfig{Store: store})
	a.SubscribePresenter(updates.add)

	var busMu sync.Mutex
	busPresenter := 0
	a.Subscribe(func(ev Event) {
		if ev.Type == EventPresenter {
			busMu.Lock()
			busPresenter++
			busMu.Unlock()
		}
	})

	out, err := a.Run(context.Background(), "你好")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out == "" {
		t.Fatal("empty output")
	}

	seenReset := false
	for _, u := range updates.all() {
		if u.Reset && u.View != nil {
			seenReset = true
		}
		if u.Err != "" {
			t.Fatalf("update err: %s", u.Err)
		}
	}
	if !seenReset {
		t.Fatal("no Reset update with full view")
	}
	snap := updates.lastSnapshot()
	if snap == nil {
		t.Fatal("no snapshot in updates")
	}
	if snap.Outcome != presenter.OutcomeCompleted {
		t.Fatalf("outcome = %s", snap.Outcome)
	}
	if snap.UserRef.Preview != "你好" || snap.AssistantRef.Preview == "" {
		t.Fatalf("refs user=%+v assistant=%+v", snap.UserRef, snap.AssistantRef)
	}
	loaded, found, err := store.Load(context.Background(), snap.TurnID)
	if err != nil || !found {
		t.Fatalf("store load found=%v err=%v", found, err)
	}
	if loaded.TurnID != snap.TurnID || loaded.SchemaVersion != presenter.CurrentSchemaVersion {
		t.Fatalf("loaded %+v", loaded)
	}
	view, ok := a.PresenterView()
	if !ok || !view.Finished() {
		t.Fatalf("view ok=%v finished=%v", ok, view.Finished())
	}
	busMu.Lock()
	defer busMu.Unlock()
	if busPresenter == 0 {
		t.Fatal("no EventPresenter on bus")
	}
}

// 工具审批拒绝：审批项以 rejected 结局进投影与快照。
func TestPresenterApprovalRejected(t *testing.T) {
	wt := &confirmTool{name: "write_file"}
	llm := &scriptedLLM{}
	a := newScriptedAgent(t, llm, wt)
	a.SetInteractionHandler(InteractionFuncs{
		OnConfirmTool: func(_ context.Context, c ToolCall) (bool, string) {
			return false, "不允许写入"
		},
	})
	store := presenter.NewMemoryStore()
	a.EnablePresenter(PresenterConfig{Store: store})
	llm.rounds = []string{toolRound(ToolCall{ID: "c1", Function: Function{Name: "write_file", Arguments: `{"path":"x"}`}})}

	if _, err := a.Run(context.Background(), "写文件"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	view, _ := a.PresenterView()
	if len(view.Approvals) != 1 {
		t.Fatalf("approvals = %+v", view.Approvals)
	}
	ap := view.Approvals[0]
	if ap.ID != "c1" || ap.Status != presenter.ApprovalRejected || ap.Reason != "不允许写入" {
		t.Fatalf("approval %+v", ap)
	}
	if ap.ToolName != "write_file" || ap.ArgsRef.Preview == "" {
		t.Fatalf("approval projection %+v", ap)
	}
	if len(view.PendingApprovals()) != 0 {
		t.Fatal("pending approvals should be empty after resolution")
	}
}

// 反问：问题原文作答案键时归一为 q<序号> 对账。
func TestPresenterAskAnswered(t *testing.T) {
	llm := &scriptedLLM{}
	a := newScriptedAgent(t, llm)
	if err := a.Register(NewAskUserTool(a)); err != nil {
		t.Fatal(err)
	}
	a.SetInteractionHandler(InteractionFuncs{
		OnAskUser: func(_ context.Context, req AskUserRequest) (AskUserResponse, error) {
			return AskUserResponse{Answers: map[string]string{"选哪个方案": "A"}}, nil
		},
	})
	a.EnablePresenter(PresenterConfig{Store: presenter.NewMemoryStore()})
	llm.rounds = []string{toolRound(ToolCall{
		ID: "ask1",
		Function: Function{
			Name:      "ask_user_question",
			Arguments: `{"questions":[{"question":"选哪个方案","options":["A","B"]}]}`,
		},
	})}

	if _, err := a.Run(context.Background(), "帮我选"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	view, _ := a.PresenterView()
	if len(view.Asks) != 1 || view.Asks[0].Status != presenter.AskAnswered {
		t.Fatalf("asks %+v", view.Asks)
	}
	if view.Asks[0].Answers["q0"] != "A" {
		t.Fatalf("answers %+v", view.Asks[0].Answers)
	}
}

// 模型错误：错误卡（分类/标题/建议/原始引用）+ model_error 结局。
func TestPresenterModelErrorCard(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":{"code":"invalid_api_key","message":"bad key"}}`)
	}))
	defer srv.Close()

	a := newModelErrorAgent(t, srv.URL)
	store := presenter.NewMemoryStore()
	a.EnablePresenter(PresenterConfig{Store: store})

	if _, err := a.Run(context.Background(), "继续"); err == nil {
		t.Fatal("expected error")
	}
	view, _ := a.PresenterView()
	if view.Outcome != presenter.OutcomeModelError {
		t.Fatalf("outcome = %s", view.Outcome)
	}
	if len(view.Errors) != 1 {
		t.Fatalf("errors %+v", view.Errors)
	}
	card := view.Errors[0]
	if card.Category != presenter.ErrCatAuth || card.StatusCode != 401 ||
		!strings.Contains(card.Title, "401") || card.Suggestion == "" ||
		card.DetailRef.Preview == "" || card.Status != presenter.ErrorActive {
		t.Fatalf("card %+v", card)
	}
	loaded, found, err := store.Load(context.Background(), view.TurnID)
	if err != nil || !found || len(loaded.Errors) != 1 {
		t.Fatalf("snapshot found=%v err=%v errors=%+v", found, err, loaded.Errors)
	}
}

// 队列：空闲入队/编辑/删除进投影；deferred 跨轮回放。
func TestPresenterQueueLifecycle(t *testing.T) {
	a := newTestAgent(t)
	a.EnablePresenter(PresenterConfig{Store: presenter.NewMemoryStore()})

	keep, _ := a.Enqueue(EnqueueRequest{Message: "稍后做", Mode: InputModeFollowUp})
	drop, _ := a.Enqueue(EnqueueRequest{Message: "删掉我", Mode: InputModeFollowUp})
	if !a.UpdateQueuedInput(keep.ID, "稍后做（改）") {
		t.Fatal("update failed")
	}
	if !a.RemoveQueuedInput(drop.ID) {
		t.Fatal("remove failed")
	}
	view, _ := a.PresenterView()
	var keepItem, dropItem *presenter.QueuedItem
	for i := range view.Queue {
		switch view.Queue[i].ID {
		case keep.ID:
			keepItem = &view.Queue[i]
		case drop.ID:
			dropItem = &view.Queue[i]
		}
	}
	if keepItem == nil || keepItem.Ref.Preview != "稍后做（改）" || keepItem.Status != presenter.QueuedWaiting {
		t.Fatalf("keep %+v", keepItem)
	}
	if dropItem == nil || dropItem.Status != presenter.QueuedCleared {
		t.Fatalf("drop %+v", dropItem)
	}

	// deferred 后下一轮回放为等待项，清理项不复活。
	b := a.Presenter()
	b.HandleEvent(Event{Type: EventQueueDeferred, Data: QueueDeferredEventData{
		Reason: "completed", Items: []QueuedInput{keep},
	}})
	if _, err := b.Apply(presenter.Event{
		Kind: presenter.EventTurnFinished, Outcome: presenter.OutcomeCompleted,
	}); err != nil {
		t.Fatal(err)
	}
	upd, err := b.Apply(presenter.Event{
		Kind: presenter.EventTurnStarted, TurnID: "run-next", RunID: "run-next",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !upd.Reset || upd.View == nil {
		t.Fatalf("reset update %+v", upd)
	}
	waiting := upd.View.WaitingQueue()
	if len(waiting) != 1 || waiting[0].ID != keep.ID {
		t.Fatalf("waiting %+v", waiting)
	}
}

// 未启用 presenter 时零行为变化：总线无 EventPresenter。
func TestPresenterDisabledByDefault(t *testing.T) {
	llm := &scriptedLLM{}
	a := newScriptedAgent(t, llm)
	if a.Presenter() != nil {
		t.Fatal("presenter should be nil by default")
	}
	var mu sync.Mutex
	seen := 0
	a.Subscribe(func(ev Event) {
		if ev.Type == EventPresenter {
			mu.Lock()
			seen++
			mu.Unlock()
		}
	})
	if _, err := a.Run(context.Background(), "你好"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if seen != 0 {
		t.Fatalf("EventPresenter seen %d times while disabled", seen)
	}
	if _, ok := a.PresenterView(); ok {
		t.Fatal("PresenterView should be ok=false while disabled")
	}
}

// 装配路径：WithStores(sqlite Bundle) + WithPresenter，
// 快照落进 turn_view_snapshots 表且可按会话列出（历史渲染）。
func TestPresenterSQLiteBundleWiring(t *testing.T) {
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	llm := &scriptedLLM{}
	srv := httptest.NewServer(llm)
	defer srv.Close()

	a, err := New(
		WithWorkDir(t.TempDir()),
		WithModel("test-model"),
		WithEndpoint(srv.URL, "test-key"),
		WithStores(st.Bundle()),
		WithPresenter(PresenterConfig{}), // Store 回退 Bundle.Presenter
	)
	if err != nil {
		t.Fatal(err)
	}
	if a.Presenter() == nil {
		t.Fatal("presenter not enabled via option")
	}
	if _, err := a.Run(context.Background(), "你好"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	view, _ := a.PresenterView()
	snaps := st.PresenterSnapshots()
	loaded, found, err := snaps.Load(context.Background(), view.TurnID)
	if err != nil || !found {
		t.Fatalf("sqlite load found=%v err=%v", found, err)
	}
	if loaded.Outcome != presenter.OutcomeCompleted {
		t.Fatalf("outcome %s", loaded.Outcome)
	}
	vol, err := snaps.SessionVolume(context.Background(), loaded.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if vol.Snapshots != 1 || vol.BodyBytes == 0 {
		t.Fatalf("volume %+v (body bytes should be recorded)", vol)
	}
}

// 步骤清单经总线翻译进步骤树；reasoning delta 不进投影。
func TestPresenterTranslateStepsAndIgnoreDelta(t *testing.T) {
	b := NewPresenterBridge(PresenterConfig{})
	updates := &presenterUpdates{}
	b.Subscribe(updates.add)
	b.HandleEvent(Event{Type: EventRunState, Data: RunStatus{RunID: "run-1", Phase: RunPhaseThinking, Step: 1}})
	b.HandleEvent(Event{Type: EventReasoning, Data: "思考增量"})
	b.HandleEvent(Event{Type: EventSteps, Data: []TaskStep{
		{Title: "调研", Status: "done"},
		{Title: "实现", Status: "in_progress"},
	}})
	view, ok := b.View()
	if !ok || len(view.Steps) != 2 {
		t.Fatalf("view %+v", view)
	}
	if view.Steps[0].Status != presenter.StepDone || view.Steps[1].Status != presenter.StepInProgress {
		t.Fatalf("steps %+v", view.Steps)
	}
	if view.Reasoning.Present {
		t.Fatal("reasoning delta must not enter presenter")
	}
	done, total := view.StepProgress()
	if done != 1 || total != 2 {
		t.Fatalf("progress %d/%d", done, total)
	}
}
