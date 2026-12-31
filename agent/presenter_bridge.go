package agent

import (
	"context"
	"sync"
	"time"

	"github.com/flint-way/core/presenter"
)

// DefaultPresenterSnapshotMaxBytes 是单轮快照落盘的默认字节
// 预算（与 sqlite 存储默认值一致）。超限先瘦身、仍超叫停
// 报错并经 PresenterUpdate.Err 出声，绝不静默丢快照。
const DefaultPresenterSnapshotMaxBytes = 256 << 10

// PresenterConfig 配置 presenter 产生端桥。零值可用：Store
// 为空时 EnablePresenter 回退到 store.Bundle.Presenter，仍为
// 空则只做实时投影不落盘（历史快照不可用，端侧应知晓）。
type PresenterConfig struct {
	Store            presenter.SnapshotStore
	SnapshotMaxBytes int // <=0 用默认值
	Reducer          *presenter.Reducer
}

// PresenterUpdate 是一次归约的增量输出，三端共用同一 JSON
// 契约：Reset=true 时 View 为新一轮权威全量（丢弃本地旧
// 状态），否则按 Patches 增量对账；Revision 跳号时端侧应
// 调 PresenterView()（或向宿主请求全量）对账，不要猜中间
// 状态。Snapshot 仅在轮次结束时携带（已尝试落盘）；Err
// 非空表示归约或落盘失败已出声，Patches 可能为空。
type PresenterUpdate struct {
	SessionID string                      `json:"session_id,omitempty"`
	TurnID    string                      `json:"turn_id,omitempty"`
	RunID     string                      `json:"run_id,omitempty"`
	Revision  int64                       `json:"revision"`
	Reset     bool                        `json:"reset,omitempty"`
	View      *presenter.TurnView         `json:"view,omitempty"`
	Patches   []presenter.Patch           `json:"patches,omitempty"`
	Snapshot  *presenter.TurnViewSnapshot `json:"snapshot,omitempty"`
	Err       string                      `json:"err,omitempty"`
}

// PresenterBridge 是 agent 产生端到 presenter 的桥：把现有
// agent 离散事件（总线翻译 + 审批/反问/错误/轮次结局的显式
// 钩子）归约成 TurnView 并广播 Patch，轮次结束冻结快照
// 落盘。流式 token/reasoning delta 是热路径，永不进桥。
//
// 桥可独立使用（NewPresenterBridge + HandleEvent/Apply），
// 也可由 Agent.EnablePresenter 装配（自动订阅总线并接通
// 显式钩子）。订阅回调在产生端 goroutine 上同步调用，必须
// 快速非阻塞（与事件总线同一约束）；慢回调会拖住 agent loop。
type PresenterBridge struct {
	mu       sync.Mutex
	reducer  *presenter.Reducer
	store    presenter.SnapshotStore
	maxBytes int

	view    presenter.TurnView
	hasView bool
	active  bool // 一轮进行中（turn_started 后、turn_finished 前）

	// pending 是跨轮携带的排队输入（等待/deferred）：新一轮
	// 开始时回放到新视图，消费/清理时移除。顺序保入队序。
	pending      map[string]QueuedInput
	pendingOrder []string

	subs    map[int64]func(PresenterUpdate)
	nextSub int64
	idSeq   int64
	lastErr error

	publish func(PresenterUpdate) // 可选：同步转发到 agent 事件总线
	unsub   func()                // 总线取消订阅（Agent 装配时设置）
}

// NewPresenterBridge 创建独立桥（不绑 Agent）。
func NewPresenterBridge(cfg PresenterConfig) *PresenterBridge {
	b := &PresenterBridge{
		reducer:  cfg.Reducer,
		store:    cfg.Store,
		maxBytes: cfg.SnapshotMaxBytes,
		pending:  make(map[string]QueuedInput),
		subs:     make(map[int64]func(PresenterUpdate)),
	}
	if b.reducer == nil {
		b.reducer = presenter.DefaultReducer()
	}
	if b.maxBytes <= 0 {
		b.maxBytes = DefaultPresenterSnapshotMaxBytes
	}
	return b
}

// Subscribe 订阅增量更新，返回取消订阅函数。
func (b *PresenterBridge) Subscribe(fn func(PresenterUpdate)) func() {
	if b == nil || fn == nil {
		return func() {}
	}
	b.mu.Lock()
	b.nextSub++
	id := b.nextSub
	b.subs[id] = fn
	b.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.subs, id)
			b.mu.Unlock()
		})
	}
}

// View 返回当前轮次投影全量（Revision 跳号对账用）。
func (b *PresenterBridge) View() (presenter.TurnView, bool) {
	if b == nil {
		return presenter.TurnView{}, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.hasView {
		return presenter.TurnView{}, false
	}
	return b.view.Clone(), true
}

// LastError 返回最近一次归约/落盘错误（无则 nil）。错误同时
// 经 PresenterUpdate.Err 广播，这里供宿主轮询/日志使用。
func (b *PresenterBridge) LastError() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastErr
}

// Close 解除总线订阅（独立桥无操作）。已保存快照不受影响。
func (b *PresenterBridge) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	unsub := b.unsub
	b.unsub = nil
	b.mu.Unlock()
	if unsub != nil {
		unsub()
	}
}

func (b *PresenterBridge) nextID(prefix string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.idSeq++
	return prefix + "-" + itoa(b.idSeq)
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// Apply 归约一个 presenter 语义事件并广播。turn_started 触发
// 新一轮重置（回放跨轮排队项）；turn_finished 冻结并落盘
// 快照。返回本次更新（TurnID 为空表示无广播，如重复事件
// 无语义变化）与错误（错误同时经更新 Err 广播出声）。
func (b *PresenterBridge) Apply(ev presenter.Event) (PresenterUpdate, error) {
	return b.apply(ev, -1)
}

func (b *PresenterBridge) apply(ev presenter.Event, bodyBytes int) (PresenterUpdate, error) {
	b.mu.Lock()
	upd, broadcast, err := b.applyLocked(ev, bodyBytes)
	subs := b.subscribersLocked()
	publish := b.publish
	b.mu.Unlock()
	if broadcast {
		b.deliver(upd, subs, publish)
	}
	return upd, err
}

func (b *PresenterBridge) subscribersLocked() []func(PresenterUpdate) {
	if len(b.subs) == 0 {
		return nil
	}
	out := make([]func(PresenterUpdate), 0, len(b.subs))
	for _, fn := range b.subs {
		out = append(out, fn)
	}
	return out
}

func (b *PresenterBridge) deliver(upd PresenterUpdate, subs []func(PresenterUpdate), publish func(PresenterUpdate)) {
	for _, fn := range subs {
		func() {
			defer func() { _ = recover() }() // 订阅者 panic 不拖垮产生端
			fn(upd)
		}()
	}
	if publish != nil {
		publish(upd)
	}
}

// applyLocked 在锁内归约。bodyBytes>=0 时快照落盘记录正文体积。
func (b *PresenterBridge) applyLocked(ev presenter.Event, bodyBytes int) (PresenterUpdate, bool, error) {
	if ev.At.IsZero() {
		ev.At = time.Now()
	}
	reset := false
	if ev.Kind == presenter.EventTurnStarted {
		// 同一轮的 turn_started 可能来自总线翻译与显式钩子
		// 两路（顺序不定）：已开轮时只补字段，不重置丢状态。
		sameTurn := b.hasView && b.active &&
			((ev.TurnID != "" && b.view.TurnID == ev.TurnID) ||
				(ev.RunID != "" && b.view.RunID == ev.RunID))
		if !sameTurn {
			b.startTurnLocked(ev.SessionID, ev.TurnID, ev.RunID)
			reset = true
		}
	} else if !b.hasView {
		// 轮次外事件（如空闲时入队）：建占位视图承载队列气泡，
		// TurnID 为空表示尚无轮次；turn_started 时整体重置。
		b.view = presenter.NewTurnView(ev.SessionID, ev.TurnID)
		b.hasView = true
	}

	// 排队项跨轮携带记账（与归约同锁，避免竞态丢项）。
	switch ev.Kind {
	case presenter.EventInputQueued:
		if ev.Queued != nil {
			b.pendingAddLocked(queuedInputFromPresenter(*ev.Queued))
		}
	case presenter.EventInputConsumed, presenter.EventInputCleared:
		for _, id := range evQueuedIDs(ev) {
			b.pendingRemoveLocked(id)
		}
	case presenter.EventPreempted:
		if ev.Preempt != nil {
			for _, id := range ev.Preempt.ConsumedIDs {
				b.pendingRemoveLocked(id)
			}
		}
	}

	next, patches, err := b.reducer.Apply(b.view, ev)
	if err != nil {
		b.lastErr = err
		upd := b.updateLocked(nil, reset, nil)
		upd.Err = err.Error()
		return upd, true, err
	}
	b.view = next

	var snap *presenter.TurnViewSnapshot
	var saveErr error
	if ev.Kind == presenter.EventTurnStarted && reset {
		b.active = true
		// 回放跨轮排队项进新视图（deferred 项以等待态呈现；
		// 上一轮快照已保留其 deferred 语义）。
		for _, id := range b.pendingOrder {
			item, ok := b.pending[id]
			if !ok {
				continue
			}
			q := presenterQueuedItem(item)
			nv, ps, rerr := b.reducer.Apply(b.view, presenter.Event{
				Kind: presenter.EventInputQueued, At: ev.At, Queued: &q,
			})
			if rerr != nil {
				b.lastErr = rerr
				saveErr = rerr
				break
			}
			b.view = nv
			patches = append(patches, ps...)
		}
	}
	if ev.Kind == presenter.EventTurnFinished {
		b.active = false
		s := presenter.Snapshot(b.view)
		s, saveErr = b.saveSnapshotLocked(s, bodyBytes)
		snap = &s
		if saveErr != nil {
			b.lastErr = saveErr
		}
		// 未消费排队项（等待/deferred）跨轮携带，其余丢弃。
		b.rebuildPendingLocked()
	}

	if len(patches) == 0 && !reset && snap == nil && saveErr == nil {
		return PresenterUpdate{}, false, nil
	}
	upd := b.updateLocked(patches, reset, snap)
	if saveErr != nil {
		upd.Err = saveErr.Error()
	}
	return upd, true, saveErr
}

func (b *PresenterBridge) updateLocked(patches []presenter.Patch, reset bool, snap *presenter.TurnViewSnapshot) PresenterUpdate {
	upd := PresenterUpdate{
		SessionID: b.view.SessionID,
		TurnID:    b.view.TurnID,
		RunID:     b.view.RunID,
		Revision:  b.view.Revision,
		Reset:     reset,
		Patches:   patches,
		Snapshot:  snap,
	}
	if reset {
		v := b.view.Clone()
		upd.View = &v
	}
	return upd
}

// startTurnLocked 重置为新一轮视图。TurnID 缺省用 RunID
// （一轮 = 一次 Run；followup/抢占在同一 Run 内续跑不另开
// 轮次，与端侧一气泡一 Run 的呈现一致）。
func (b *PresenterBridge) startTurnLocked(sessionID, turnID, runID string) {
	if turnID == "" {
		turnID = runID
	}
	if sessionID == "" && b.hasView {
		sessionID = b.view.SessionID
	}
	b.view = presenter.NewTurnView(sessionID, turnID)
	b.view.RunID = runID
	b.hasView = true
}

// saveSnapshotLocked 先守字节预算（超限瘦身、仍超叫停报错
// 且不落盘），返回实际落盘的快照（可能已瘦身，端侧历史
// 渲染与落盘一致）。无存储时原样返回、不报错。
func (b *PresenterBridge) saveSnapshotLocked(snap presenter.TurnViewSnapshot, bodyBytes int) (presenter.TurnViewSnapshot, error) {
	if snap.TurnID == "" {
		return snap, nil
	}
	data, err := presenter.EncodeWithBudget(snap, b.maxBytes)
	if err != nil {
		return snap, err
	}
	if slimmed, derr := presenter.DecodeSnapshot(data); derr == nil {
		snap = slimmed
	}
	if b.store == nil {
		return snap, nil
	}
	ctx := context.Background()
	if bodyBytes >= 0 {
		if aware, ok := b.store.(presenter.BodyAwareSnapshotStore); ok {
			return snap, aware.SaveWithBodyBytes(ctx, snap, bodyBytes)
		}
	}
	return snap, b.store.Save(ctx, snap)
}

func (b *PresenterBridge) pendingAddLocked(item QueuedInput) {
	if item.ID == "" {
		return
	}
	if _, ok := b.pending[item.ID]; !ok {
		b.pendingOrder = append(b.pendingOrder, item.ID)
	}
	b.pending[item.ID] = item
}

func (b *PresenterBridge) pendingRemoveLocked(id string) {
	if _, ok := b.pending[id]; !ok {
		return
	}
	delete(b.pending, id)
	for i, x := range b.pendingOrder {
		if x == id {
			b.pendingOrder = append(b.pendingOrder[:i], b.pendingOrder[i+1:]...)
			break
		}
	}
}

func (b *PresenterBridge) rebuildPendingLocked() {
	keep := make(map[string]bool)
	for _, q := range b.view.Queue {
		if q.Status == presenter.QueuedWaiting || q.Status == presenter.QueuedDeferred {
			keep[q.ID] = true
		}
	}
	for id := range b.pending {
		if !keep[id] {
			b.pendingRemoveLocked(id)
		}
	}
}

func evQueuedIDs(ev presenter.Event) []string {
	ids := append([]string(nil), ev.QueuedIDs...)
	if ev.QueuedID != "" {
		ids = append([]string{ev.QueuedID}, ids...)
	}
	return ids
}
