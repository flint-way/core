package memory

import (
	"encoding/json"
	"fmt"
	"github.com/flint-way/core/types"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Session 代表一次对话会话
type Session struct {
	ID        string          `json:"id"`
	Title     string          `json:"title"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
	Messages  []types.Message `json:"messages"`
	Summary   string          `json:"summary,omitempty"` // 压缩摘要
}

// MemoryStore 会话持久化存储（JSON 文件）
type MemoryStore struct {
	Dir      string // 存储目录
	sessions map[string]*Session
	mu       sync.RWMutex
	seq      atomic.Uint64 // 同进程内单调递增，配合时间戳与随机后缀保证 ID 唯一
}

func NewMemoryStore(dir string) (*MemoryStore, error) {
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".flintway", "sessions")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("创建存储目录失败: %w", err)
	}

	store := &MemoryStore{
		Dir:      dir,
		sessions: make(map[string]*Session),
	}
	if err := store.loadAll(); err != nil {
		return nil, err
	}
	return store, nil
}

// loadAll 启动时加载所有会话
func (m *MemoryStore) loadAll() error {
	entries, err := os.ReadDir(m.Dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		path := filepath.Join(m.Dir, e.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var s Session
		if err := json.Unmarshal(data, &s); err != nil {
			continue
		}
		if strings.TrimSpace(s.ID) == "" {
			continue
		}
		m.sessions[s.ID] = &s
	}
	return nil
}

// Create 创建新会话
// Create 新建会话。ID 由纳秒时间戳 + 单调递增序号 + 随机后缀组成：
// Windows 时钟粒度约 0.5ms～15ms，连续两次 Create 在同一 tick 内会拿到相同
// UnixNano，仅靠时间戳会互相覆盖；单调序号保证同进程内唯一，随机后缀保证跨进程唯一。
func (m *MemoryStore) Create(title string) *Session {
	m.mu.Lock()
	defer m.mu.Unlock()

	id := fmt.Sprintf("session_%d_%d_%04x", time.Now().UnixNano(), m.seq.Add(1), rand.Uint32()&0xffff)
	now := time.Now()
	s := &Session{
		ID:        id,
		Title:     title,
		CreatedAt: now,
		UpdatedAt: now,
		Messages:  []types.Message{},
	}
	m.sessions[id] = s
	m.save(s)
	return s
}

// Save 保存会话
func (m *MemoryStore) Save(s *Session) error {
	if s == nil || !isSafeSessionID(s.ID) {
		return fmt.Errorf("无效会话 ID")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s.UpdatedAt = time.Now()
	m.sessions[s.ID] = s
	return m.save(s)
}

func isSafeSessionID(id string) bool {
	if id == "" || len(id) > 80 {
		return false
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

func (m *MemoryStore) save(s *Session) error {
	if s == nil || !isSafeSessionID(s.ID) {
		return fmt.Errorf("无效会话 ID")
	}
	path := filepath.Join(m.Dir, s.ID+".json")
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0644); err != nil {
		return os.WriteFile(path, data, 0644)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return os.WriteFile(path, data, 0644)
	}
	return nil
}

// Get 获取会话
func (m *MemoryStore) Get(id string) (*Session, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sessions[id]
	return s, ok
}

// List 列出所有会话
func (m *MemoryStore) List() []*Session {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var list []*Session
	for _, s := range m.sessions {
		list = append(list, s)
	}
	return list
}

// Delete 删除会话
func (m *MemoryStore) Delete(id string) error {
	if !isSafeSessionID(id) {
		return fmt.Errorf("无效会话 ID: %q", id)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, id)
	path := filepath.Join(m.Dir, id+".json")
	return os.Remove(path)
}

// AppendMessage 追加消息并自动保存
func (m *MemoryStore) AppendMessage(sessionID string, msg types.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok {
		return fmt.Errorf("会话不存在: %s", sessionID)
	}
	s.Messages = append(s.Messages, msg)
	s.UpdatedAt = time.Now()
	return m.save(s)
}

// ReplaceMessages 替换整个消息历史（用于修剪/摘要后）
func (m *MemoryStore) ReplaceMessages(sessionID string, messages []types.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok {
		return fmt.Errorf("会话不存在: %s", sessionID)
	}
	s.Messages = messages
	s.UpdatedAt = time.Now()
	return m.save(s)
}

// SetSummary 设置会话摘要
func (m *MemoryStore) SetSummary(sessionID, summary string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok {
		return fmt.Errorf("会话不存在: %s", sessionID)
	}
	s.Summary = summary
	s.UpdatedAt = time.Now()
	return m.save(s)
}
