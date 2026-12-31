package recipe

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// 收件箱条目种类。notify_draft 是 notify 占位的降级产物：
// 只是一条待用户采纳的草稿，引擎从不发送。
const (
	EntryRun         = "run"
	EntryNotifyDraft = "notify_draft"
)

// 运行状态。
const (
	StatusOK                = "ok"
	StatusFiltered          = "filtered"
	StatusNeedsConfirmation = "needs_confirmation"
	StatusDenied            = "denied"
	StatusError             = "error"
)

// Entry 是隔离收件箱里的一条记录。无人值守运行的全部产物
// 都只落在这里（铃铛/收件箱 UI 读取），不进对话、不外发。
type Entry struct {
	ID       string       `json:"id"`
	At       time.Time    `json:"at"`
	RecipeID string       `json:"recipe_id"`
	Kind     string       `json:"kind"`
	Status   string       `json:"status"`
	Summary  string       `json:"summary,omitempty"`
	Outputs  []StepOutput `json:"outputs,omitempty"`
	Draft    *Draft       `json:"draft,omitempty"`
}

// Draft 是 notify 降级生成的草稿。
type Draft struct {
	Channel string `json:"channel"`
	Text    string `json:"text"`
}

// Inbox 是隔离收件箱接口，宿主可接 SQLite；默认内存实现。
type Inbox interface {
	Append(Entry) error
}

// MemoryInbox 是内存收件箱（测试与无持久化宿主用）。
type MemoryInbox struct {
	mu      sync.Mutex
	entries []Entry
}

func (m *MemoryInbox) Append(e Entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries = append(m.entries, e)
	return nil
}

// List 返回条目副本。
func (m *MemoryInbox) List() []Entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Entry(nil), m.entries...)
}

// FileInbox 是本地只追加 JSONL 收件箱：每条一行、O_APPEND、
// 文件 0600 / 目录 0700。只追加不改写，历史不可篡改重排。
type FileInbox struct {
	mu   sync.Mutex
	path string
}

// NewFileInbox 打开（或创建）path 处的只追加收件箱文件。
func NewFileInbox(path string) (*FileInbox, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("recipe: 创建收件箱目录失败: %w", err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("recipe: 打开收件箱文件失败: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	return &FileInbox{path: path}, nil
}

func (fi *FileInbox) Append(e Entry) error {
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	fi.mu.Lock()
	defer fi.mu.Unlock()
	f, err := os.OpenFile(fi.path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("recipe: 追加收件箱失败: %w", err)
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("recipe: 追加收件箱失败: %w", err)
	}
	return nil
}
