package proactive

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// FileStore 是 Store 的 JSON 文件持久化实现：投递历史落盘，
// 进程重启后门控的去重/限频/最小间隔判断与重启前一致，
// 不会因内存历史丢失而重复投递同一内容/DedupKey。
// 并发安全；写入走 tmp+rename 原子替换。max > 0 时只保留最近
// max 条（与 MemoryStore 同语义），<=0 不限（不推荐长驻使用）。
type FileStore struct {
	mu    sync.RWMutex
	path  string
	max   int
	items []Delivery // 追加顺序（旧→新）
}

// NewFileStore 打开（或创建）path 处的投递历史文件。
// 文件不存在视为空历史；文件损坏返回 error（不静默清空，
// 以免去重历史丢失导致重复投递——宿主应处理或换路径）。
func NewFileStore(path string, max int) (*FileStore, error) {
	if path == "" {
		return nil, fmt.Errorf("proactive: FileStore path 不能为空")
	}
	s := &FileStore{path: path, max: max}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, fmt.Errorf("proactive: 读取投递历史失败: %w", err)
	}
	if len(data) == 0 {
		return s, nil
	}
	var items []Delivery
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, fmt.Errorf("proactive: 投递历史文件损坏（拒绝静默清空以免重复投递）: %w", err)
	}
	s.items = items
	s.trimLocked()
	return s, nil
}

func (s *FileStore) trimLocked() {
	if s.max > 0 && len(s.items) > s.max {
		s.items = append([]Delivery(nil), s.items[len(s.items)-s.max:]...)
	}
}

// Append 实现 Store：追加并原子落盘；落盘失败回滚内存追加并返回 error，
// 保证内存与磁盘一致（Engine 据此审计 store_error）。
func (s *FileStore) Append(_ context.Context, d Delivery) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.items
	s.items = append(append([]Delivery(nil), s.items...), d.Clone())
	s.trimLocked()
	if err := s.persistLocked(); err != nil {
		s.items = prev
		return err
	}
	return nil
}

func (s *FileStore) persistLocked() error {
	data, err := json.Marshal(s.items)
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Recent 实现 Store，返回最新在前的拷贝。
func (s *FileStore) Recent(_ context.Context, limit int) ([]Delivery, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := len(s.items)
	if limit > 0 && limit < n {
		n = limit
	}
	out := make([]Delivery, 0, n)
	for i := len(s.items) - 1; i >= len(s.items)-n; i-- {
		out = append(out, s.items[i].Clone())
	}
	return out, nil
}

// Len 返回当前保存的投递条数。
func (s *FileStore) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.items)
}
