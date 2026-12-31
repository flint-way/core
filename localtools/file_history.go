package localtools

import (
	"fmt"
	"os"
	"sync"
	"time"
)

const (
	maxSnapshots     = 50
	maxSnapshotBytes = 2 * 1024 * 1024
)

// FileSnapshot 记录单次文件写入/编辑/删除前的磁盘状态，用于 /undo 事务回滚。
type FileSnapshot struct {
	Path       string
	Existed    bool
	Content    []byte
	Mode       os.FileMode
	RecordedAt time.Time
}

// FileSnapshotSummary 是给前端或 CLI 展示的轻量快照摘要。
type FileSnapshotSummary struct {
	Path       string    `json:"path"`
	Existed    bool      `json:"existed"`
	Size       int       `json:"size"`
	RecordedAt time.Time `json:"recorded_at"`
}

// FileHistory 线程安全地维护最近的文件写入快照栈。
type FileHistory struct {
	mu    sync.Mutex
	stack []FileSnapshot
}

// NewFileHistory 创建文件历史快照栈。
func NewFileHistory() *FileHistory {
	return &FileHistory{}
}

// RecordBeforeWrite 在写/改/删前拍摄文件快照；超过 2MB 的文件不缓存以控制内存。
func (h *FileHistory) RecordBeforeWrite(absPath string) {
	if h == nil || absPath == "" {
		return
	}
	snap := FileSnapshot{
		Path:       absPath,
		Mode:       0o644,
		RecordedAt: time.Now(),
	}
	info, err := os.Stat(absPath)
	if err == nil && !info.IsDir() {
		if info.Size() > maxSnapshotBytes {
			return
		}
		data, rErr := os.ReadFile(absPath)
		if rErr != nil {
			return
		}
		snap.Existed = true
		snap.Content = data
		snap.Mode = info.Mode()
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	h.stack = append(h.stack, snap)
	if len(h.stack) > maxSnapshots {
		h.stack = h.stack[len(h.stack)-maxSnapshots:]
	}
}

// UndoLast 恢复最近一次文件写入/编辑/删除前的状态。
func (h *FileHistory) UndoLast() (string, error) {
	if h == nil {
		return "", fmt.Errorf("未启用文件快照历史")
	}
	h.mu.Lock()
	if len(h.stack) == 0 {
		h.mu.Unlock()
		return "", fmt.Errorf("没有可撤销的文件改动")
	}
	snap := h.stack[len(h.stack)-1]
	h.stack = h.stack[:len(h.stack)-1]
	h.mu.Unlock()

	if !snap.Existed {
		if err := os.Remove(snap.Path); err != nil && !os.IsNotExist(err) {
			return "", fmt.Errorf("撤销新建文件失败: %w", err)
		}
		return fmt.Sprintf("已撤销新建并删除文件: %s", snap.Path), nil
	}

	mode := snap.Mode
	if mode == 0 {
		mode = 0o644
	}
	if err := os.WriteFile(snap.Path, snap.Content, mode); err != nil {
		return "", fmt.Errorf("恢复文件失败: %w", err)
	}
	return fmt.Sprintf("已恢复文件至修改前状态: %s（%d 字节）", snap.Path, len(snap.Content)), nil
}

// Mark 返回当前快照栈深度，作为事务起点标记；配合 UndoTo 使用可把一组写操作
// 当作单个事务回滚（例如预演提交后验证失败）。
func (h *FileHistory) Mark() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.stack)
}

// UndoTo 回滚到 Mark 所记录的栈深度（弹出到 mark 为止），按后写先回滚的顺序执行。
// 返回每个被回滚文件的说明；单文件回滚失败不中断后续回滚，错误以 "path: err" 形式返回。
// 若 mark 大于当前栈深度（期间栈被压缩）则按当前栈全部回滚。
func (h *FileHistory) UndoTo(mark int) (restored []string, errs []string) {
	if h == nil {
		return nil, nil
	}
	h.mu.Lock()
	if mark < 0 {
		mark = 0
	}
	if mark > len(h.stack) {
		mark = len(h.stack)
	}
	pending := make([]FileSnapshot, len(h.stack)-mark)
	copy(pending, h.stack[mark:])
	h.stack = h.stack[:mark]
	h.mu.Unlock()

	// 后写先回滚：同一文件多次写入时按逆序恢复才能回到事务起点状态。
	for i := len(pending) - 1; i >= 0; i-- {
		snap := pending[i]
		if !snap.Existed {
			if err := os.Remove(snap.Path); err != nil && !os.IsNotExist(err) {
				errs = append(errs, fmt.Sprintf("%s: 撤销新建失败: %v", snap.Path, err))
				continue
			}
			restored = append(restored, fmt.Sprintf("已撤销新建并删除文件: %s", snap.Path))
			continue
		}
		mode := snap.Mode
		if mode == 0 {
			mode = 0o644
		}
		if err := os.WriteFile(snap.Path, snap.Content, mode); err != nil {
			errs = append(errs, fmt.Sprintf("%s: 恢复失败: %v", snap.Path, err))
			continue
		}
		restored = append(restored, fmt.Sprintf("已恢复文件至修改前状态: %s（%d 字节）", snap.Path, len(snap.Content)))
	}
	return restored, errs
}

// ListSnapshots 返回最近的文件快照摘要（从新到旧）。
func (h *FileHistory) ListSnapshots() []FileSnapshotSummary {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]FileSnapshotSummary, 0, len(h.stack))
	for i := len(h.stack) - 1; i >= 0; i-- {
		s := h.stack[i]
		out = append(out, FileSnapshotSummary{
			Path:       s.Path,
			Existed:    s.Existed,
			Size:       len(s.Content),
			RecordedAt: s.RecordedAt,
		})
	}
	return out
}
