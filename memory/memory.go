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

// MemoryStore 会话持久化存储（支持 JSON 文件与纯内存模式）
type MemoryStore struct {
	Dir      string // 存储目录
	inMemory bool
	OnSave   func(*Session)
	OnDelete func(string)
	sessions map[string]*Session
	mu       sync.RWMutex
	seq      atomic.Uint64 // 同进程内单调递增，配合时间戳与随机后缀保证 ID 唯一
}

// NewInMemoryMemoryStore 创建一个纯内存会话存储（零磁盘 IO，适用于 Wasm/无文件系统环境）。
func NewInMemoryMemoryStore() *MemoryStore {
	return &MemoryStore{
		inMemory: true,
		sessions: make(map[string]*Session),
	}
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

// LoadSession 从外部持久化（如浏览器 IndexedDB）恢复会话到内存，不触发磁盘写入或 OnSave 回调。
func (m *MemoryStore) LoadSession(s *Session) {
	if s == nil || !isSafeSessionID(s.ID) {
		return
	}
	cp := cloneSession(s)
	if cp.Messages == nil {
		cp.Messages = []types.Message{}
	}
	m.mu.Lock()
	m.sessions[cp.ID] = cp
	m.mu.Unlock()
}

// Create 创建新会话
// Create 新建会话。ID 由纳秒时间戳 + 单调递增序号 + 随机后缀组成：
// Windows 时钟粒度约 0.5ms～15ms，连续两次 Create 在同一 tick 内会拿到相同
// UnixNano，仅靠时间戳会互相覆盖；单调序号保证同进程内唯一，随机后缀保证跨进程唯一。
func (m *MemoryStore) Create(title string) *Session {
	m.mu.Lock()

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
	err := m.save(s)
	onSave := m.OnSave
	var cloned *Session
	if err == nil && onSave != nil {
		cloned = cloneSession(s)
	}
	m.mu.Unlock()

	if onSave != nil && cloned != nil {
		onSave(cloned)
	}
	// 返回副本：调用方持有的是独立对象，外部改写 Title/Messages
	// 不会篡改 store 内部状态，也不会与 AppendMessage 等并发写竞态。
	return cloneSession(s)
}

// Save 保存会话
func (m *MemoryStore) Save(s *Session) error {
	if s == nil || !isSafeSessionID(s.ID) {
		return fmt.Errorf("无效会话 ID")
	}
	m.mu.Lock()
	s.UpdatedAt = time.Now()
	// 存副本：调用方后续改写 s 不得影响 store 内部状态。
	stored := cloneSession(s)
	m.sessions[s.ID] = stored
	err := m.save(stored)
	onSave := m.OnSave
	var cloned *Session
	if err == nil && onSave != nil {
		cloned = cloneSession(stored)
	}
	m.mu.Unlock()

	if err == nil && onSave != nil && cloned != nil {
		onSave(cloned)
	}
	return err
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
	if m.inMemory {
		return nil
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

// Get 获取会话副本。返回独立拷贝：外部改写不篡改 store 内部
// 状态，与 AppendMessage/ReplaceMessages 等并发写无竞态。
// 修改后需经 Save/AppendMessage 等写回。
func (m *MemoryStore) Get(id string) (*Session, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sessions[id]
	if !ok {
		return nil, false
	}
	return cloneSession(s), true
}

// List 列出所有会话副本（每个元素均为独立拷贝，见 Get）。
func (m *MemoryStore) List() []*Session {
	m.mu.RLock()
	defer m.mu.RUnlock()
	list := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		list = append(list, cloneSession(s))
	}
	return list
}

// Delete 删除会话
func (m *MemoryStore) Delete(id string) error {
	if !isSafeSessionID(id) {
		return fmt.Errorf("无效会话 ID: %q", id)
	}
	m.mu.Lock()
	delete(m.sessions, id)
	var err error
	if !m.inMemory {
		path := filepath.Join(m.Dir, id+".json")
		err = os.Remove(path)
	}
	onDelete := m.OnDelete
	m.mu.Unlock()

	if err == nil && onDelete != nil {
		onDelete(id)
	}
	return err
}

// AppendMessage 追加消息并自动保存
func (m *MemoryStore) AppendMessage(sessionID string, msg types.Message) error {
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("会话不存在: %s", sessionID)
	}
	s.Messages = append(s.Messages, cloneSessionMessage(msg))
	s.UpdatedAt = time.Now()
	err := m.save(s)
	onSave := m.OnSave
	var cloned *Session
	if err == nil && onSave != nil {
		cloned = cloneSession(s)
	}
	m.mu.Unlock()

	if err == nil && onSave != nil && cloned != nil {
		onSave(cloned)
	}
	return err
}

// ReplaceMessages 替换整个消息历史（用于修剪/摘要后）
func (m *MemoryStore) ReplaceMessages(sessionID string, messages []types.Message) error {
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("会话不存在: %s", sessionID)
	}
	// 深拷贝入参：调用方后续改写 messages 切片/附件不影响内部状态。
	cp := make([]types.Message, len(messages))
	for i, msg := range messages {
		cp[i] = cloneSessionMessage(msg)
	}
	s.Messages = cp
	s.UpdatedAt = time.Now()
	err := m.save(s)
	onSave := m.OnSave
	var cloned *Session
	if err == nil && onSave != nil {
		cloned = cloneSession(s)
	}
	m.mu.Unlock()

	if err == nil && onSave != nil && cloned != nil {
		onSave(cloned)
	}
	return err
}

// SetSummary 设置会话摘要
func (m *MemoryStore) SetSummary(sessionID, summary string) error {
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("会话不存在: %s", sessionID)
	}
	s.Summary = summary
	s.UpdatedAt = time.Now()
	err := m.save(s)
	onSave := m.OnSave
	var cloned *Session
	if err == nil && onSave != nil {
		cloned = cloneSession(s)
	}
	m.mu.Unlock()

	if err == nil && onSave != nil && cloned != nil {
		onSave(cloned)
	}
	return err
}

// UpdateTitle 更新会话标题并保留原有的 UpdatedAt 时间戳。
func (m *MemoryStore) UpdateTitle(sessionID, title string) error {
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("会话不存在: %s", sessionID)
	}
	s.Title = title
	err := m.save(s)
	onSave := m.OnSave
	var cloned *Session
	if err == nil && onSave != nil {
		cloned = cloneSession(s)
	}
	m.mu.Unlock()

	if err == nil && onSave != nil && cloned != nil {
		onSave(cloned)
	}
	return err
}

func cloneSession(s *Session) *Session {
	if s == nil {
		return nil
	}
	cp := *s
	if s.Messages != nil {
		cp.Messages = make([]types.Message, len(s.Messages))
		for i, msg := range s.Messages {
			cp.Messages[i] = cloneSessionMessage(msg)
		}
	}
	return &cp
}

func cloneSessionMessage(msg types.Message) types.Message {
	if len(msg.Attachments) > 0 {
		atts := make([]types.Attachment, len(msg.Attachments))
		for i, att := range msg.Attachments {
			atts[i] = att
			if len(att.Metadata) > 0 {
				meta := make(map[string]string, len(att.Metadata))
				for k, v := range att.Metadata {
					meta[k] = v
				}
				atts[i].Metadata = meta
			}
		}
		msg.Attachments = atts
	}
	if len(msg.ToolCalls) > 0 {
		tcs := make([]types.ToolCall, len(msg.ToolCalls))
		copy(tcs, msg.ToolCalls)
		msg.ToolCalls = tcs
	}
	return msg
}
