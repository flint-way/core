package presenter

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// SnapshotStore 是快照落盘接口。sqlite/mem 等存储实现它；
// presenter 本身不绑存储引擎（wasm 端可用内存/IndexedDB 桥
// 实现同一接口）。Save 必须拒绝 Degraded 快照回写。
type SnapshotStore interface {
	Save(ctx context.Context, snap TurnViewSnapshot) error
	// Load 按 turnID 读取；不存在返回 found=false，不报错。
	Load(ctx context.Context, turnID string) (snap TurnViewSnapshot, found bool, err error)
	// List 按会话列出快照（StartedAt 升序，历史渲染顺序）。
	List(ctx context.Context, sessionID string) ([]TurnViewSnapshot, error)
	Delete(ctx context.Context, turnID string) error
}

// Tombstoner 是可选接口：清理原始内容时给快照留墓碑而非
// 整份删除，历史结构与状态得以保留。
type Tombstoner interface {
	TombstoneSnapshot(ctx context.Context, turnID string, at time.Time) error
}

// MemoryStore 是 SnapshotStore 的内存参考实现（测试、wasm、
// 无落盘端使用）。存取都深拷贝，调用方改动不串扰。
type MemoryStore struct {
	mu    sync.RWMutex
	snaps map[string]TurnViewSnapshot
}

// NewMemoryStore 创建空的内存快照存储。
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{snaps: make(map[string]TurnViewSnapshot)}
}

var (
	_ SnapshotStore = (*MemoryStore)(nil)
	_ Tombstoner    = (*MemoryStore)(nil)
)

func cloneSnapshot(s TurnViewSnapshot) TurnViewSnapshot {
	// 经 Restore/Snapshot 往返深拷贝，复用同一拷贝口径。
	out := Snapshot(s.Restore(RestoreOptions{KeepPendingApprovals: true}))
	out.SchemaVersion = s.SchemaVersion
	out.Tombstone = s.Tombstone
	out.DeletedAt = s.DeletedAt
	out.Degraded = s.Degraded
	// Snapshot() 会丢弃已消费队列项；存储层须原样保存，补回。
	out.Queue = append([]QueuedItem(nil), s.Queue...)
	for i := range out.Queue {
		out.Queue[i].AttachmentRefs = append([]Ref(nil), s.Queue[i].AttachmentRefs...)
	}
	return out
}

// Save 保存快照（同 TurnID 覆盖）。
func (m *MemoryStore) Save(_ context.Context, snap TurnViewSnapshot) error {
	if snap.Degraded {
		return fmt.Errorf("%w: 降级快照只读，禁止回写", ErrInvalidSnapshot)
	}
	if snap.TurnID == "" {
		return fmt.Errorf("%w: 缺少 turn_id", ErrInvalidSnapshot)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.snaps[snap.TurnID] = cloneSnapshot(snap)
	return nil
}

// Load 读取快照。
func (m *MemoryStore) Load(_ context.Context, turnID string) (TurnViewSnapshot, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	snap, ok := m.snaps[turnID]
	if !ok {
		return TurnViewSnapshot{}, false, nil
	}
	return cloneSnapshot(snap), true, nil
}

// List 列出某会话的全部快照（StartedAt 升序，TurnID 次序兜底）。
func (m *MemoryStore) List(_ context.Context, sessionID string) ([]TurnViewSnapshot, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []TurnViewSnapshot
	for _, snap := range m.snaps {
		if snap.SessionID == sessionID {
			out = append(out, cloneSnapshot(snap))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.Before(out[j].StartedAt)
		}
		return out[i].TurnID < out[j].TurnID
	})
	return out, nil
}

// Delete 删除快照（不存在也成功，幂等）。
func (m *MemoryStore) Delete(_ context.Context, turnID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.snaps, turnID)
	return nil
}

// TombstoneSnapshot 给已存快照留墓碑（不存在时显式报错，
// 清理流程据此知道自己删错了对象）。
func (m *MemoryStore) TombstoneSnapshot(_ context.Context, turnID string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	snap, ok := m.snaps[turnID]
	if !ok {
		return fmt.Errorf("%w: 快照 %q 不存在", ErrInvalidSnapshot, turnID)
	}
	snap.MarkTombstone(at)
	m.snaps[turnID] = snap
	return nil
}
