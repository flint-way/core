package recipe

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Fingerprint 是配方内容的稳定指纹。确认绑定指纹而非 ID：
// 社区配方被改过（哪怕只改一个 bound 路径）指纹即变，
// 必须重新首跑确认。
func Fingerprint(r *Recipe) string {
	raw, _ := json.Marshal(r) // map 键由 encoding/json 排序，输出确定
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ConfirmationRequest 是首跑确认时应明示给用户的内容：
// 工具白名单、全部静态绑定参数、自然语言指令（不可信）。
type ConfirmationRequest struct {
	Fingerprint string            `json:"fingerprint"`
	RecipeID    string            `json:"recipe_id"`
	Name        string            `json:"name"`
	Source      string            `json:"source"`
	Instruction string            `json:"instruction,omitempty"`
	Tools       []string          `json:"tools"`
	BoundParams map[string]string `json:"bound_params,omitempty"` // "steps[0].path" -> 字面值
	Notify      *Notify           `json:"notify,omitempty"`
}

func confirmationRequest(r *Recipe) *ConfirmationRequest {
	req := &ConfirmationRequest{
		Fingerprint: Fingerprint(r),
		RecipeID:    r.ID,
		Name:        r.Name,
		Source:      r.EffectiveSource(),
		Instruction: r.Instruction,
		Tools:       append([]string(nil), r.Tools...),
		Notify:      r.Notify,
	}
	sort.Strings(req.Tools)
	for i, s := range r.Steps {
		for _, name := range s.Bound {
			if req.BoundParams == nil {
				req.BoundParams = make(map[string]string)
			}
			req.BoundParams[fmt.Sprintf("steps[%d].%s", i, name)] = s.Params[name].(string)
		}
	}
	return req
}

// ConfirmationStore 记录已确认的配方指纹。
type ConfirmationStore interface {
	Confirmed(fingerprint string) bool
	Confirm(fingerprint string) error
}

// MemoryConfirmations 是内存确认记录。
type MemoryConfirmations struct {
	mu   sync.Mutex
	seen map[string]bool
}

func NewMemoryConfirmations() *MemoryConfirmations {
	return &MemoryConfirmations{seen: make(map[string]bool)}
}

func (m *MemoryConfirmations) Confirmed(fp string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.seen[fp]
}

func (m *MemoryConfirmations) Confirm(fp string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seen[fp] = true
	return nil
}

// FileConfirmations 是本地只追加 JSONL 确认记录：确认动作
// 只追加一行、永不改写，重启后仍有效。
type FileConfirmations struct {
	mu   sync.Mutex
	path string
	seen map[string]bool
}

type confirmationRecord struct {
	Fingerprint string    `json:"fingerprint"`
	At          time.Time `json:"at"`
}

// NewFileConfirmations 打开确认记录文件并载入已有确认。
func NewFileConfirmations(path string) (*FileConfirmations, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("recipe: 创建确认记录目录失败: %w", err)
	}
	fc := &FileConfirmations{path: path, seen: make(map[string]bool)}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("recipe: 打开确认记录失败: %w", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		var rec confirmationRecord
		if err := json.Unmarshal(sc.Bytes(), &rec); err == nil && rec.Fingerprint != "" {
			fc.seen[rec.Fingerprint] = true
		}
	}
	return fc, sc.Err()
}

func (fc *FileConfirmations) Confirmed(fp string) bool {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return fc.seen[fp]
}

func (fc *FileConfirmations) Confirm(fp string) error {
	line, err := json.Marshal(confirmationRecord{Fingerprint: fp, At: time.Now()})
	if err != nil {
		return err
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	f, err := os.OpenFile(fc.path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("recipe: 追加确认记录失败: %w", err)
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("recipe: 追加确认记录失败: %w", err)
	}
	fc.seen[fp] = true
	return nil
}
