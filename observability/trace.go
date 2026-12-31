package observability

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	DefaultMaxTraceFiles    = 50
	MaxTraceDetailBytes     = 512
	MaxUserPromptTraceBytes = 16 * 1024
)

// TraceEvent 记录 Agent 单次运行的生命周期事件。
type TraceEvent struct {
	Timestamp  time.Time `json:"timestamp"`
	RunID      string    `json:"run_id,omitempty"`
	SessionID  string    `json:"session_id,omitempty"`
	Step       int       `json:"step,omitempty"`
	Type       string    `json:"type"`
	Model      string    `json:"model,omitempty"`
	Tool       string    `json:"tool,omitempty"`
	DurationMs int64     `json:"duration_ms,omitempty"`
	Tokens     int       `json:"tokens,omitempty"`
	Status     string    `json:"status,omitempty"`
	Detail     string    `json:"detail,omitempty"`
	StopReason string    `json:"stop_reason,omitempty"`
}

var (
	traceFileMu sync.Mutex
	secretSkRe  = regexp.MustCompile(`(?i)\b(sk-[A-Za-z0-9_\-]{8,}|Bearer\s+[A-Za-z0-9._\-]{8,}|(api_?key|token|secret|password)\s*[:=]\s*[^\s,;]+)`)
)

// TruncLong 按 UTF-8 边界安全截断过长的文本。
func TruncLong(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n…(已截断，原输出共 %d 字节)", len(s))
}

// SanitizeDetail 脱敏并截断轨迹/审计详情。
func SanitizeDetail(s string) string {
	return SanitizeDetailLimit(s, MaxTraceDetailBytes)
}

// SanitizeDetailLimit 是 SanitizeDetail 的带长度上限版本。
func SanitizeDetailLimit(s string, maxBytes int) string {
	if s == "" {
		return ""
	}
	masked := secretSkRe.ReplaceAllString(s, "***MASKED***")
	return TruncLong(masked, maxBytes)
}

// IsSafeTraceID 校验 run_id / replay_id 安全性。
func IsSafeTraceID(id string) bool {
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

// WriteTraceEvent 将一条轨迹事件追加写入 dir/<run_id>.jsonl。
func WriteTraceEvent(dir string, ev TraceEvent) {
	fileID := ev.RunID
	if !IsSafeTraceID(fileID) {
		fileID = "general"
	}
	traceFileMu.Lock()
	defer traceFileMu.Unlock()
	if err := os.MkdirAll(dir, 0755); err == nil {
		path := filepath.Join(dir, fileID+".jsonl")
		if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644); err == nil {
			if data, err := json.Marshal(ev); err == nil {
				_, _ = f.Write(append(data, '\n'))
			}
			_ = f.Close()
		}
	}
}

// PruneOldTraces 清理超出 maxFiles 的旧轨迹文件。
func PruneOldTraces(dir string, maxFiles int) {
	if maxFiles <= 0 || strings.TrimSpace(dir) == "" {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type fileItem struct {
		name    string
		modTime time.Time
	}
	var items []fileItem
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".jsonl" {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		items = append(items, fileItem{name: e.Name(), modTime: info.ModTime()})
	}
	if len(items) <= maxFiles {
		return
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].modTime.After(items[j].modTime)
	})
	for _, old := range items[maxFiles:] {
		_ = os.Remove(filepath.Join(dir, old.name))
	}
}

// ListRecentTraces 返回最近的 run_id 列表（按修改时间倒序）。
func ListRecentTraces(dir string, limit int) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	type fileItem struct {
		id      string
		modTime time.Time
	}
	var items []fileItem
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".jsonl" {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		items = append(items, fileItem{
			id:      strings.TrimSuffix(e.Name(), ".jsonl"),
			modTime: info.ModTime(),
		})
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].modTime.After(items[j].modTime)
	})
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.id
	}
	return out, nil
}

// ReadTrace 读取指定 runID 的完整轨迹事件序列。
func ReadTrace(dir, runID string) ([]TraceEvent, error) {
	if !IsSafeTraceID(runID) {
		return nil, fmt.Errorf("无效 run_id: %q", runID)
	}
	path := filepath.Join(dir, runID+".jsonl")
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var events []TraceEvent
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev TraceEvent
		if err := json.Unmarshal([]byte(line), &ev); err == nil {
			events = append(events, ev)
		}
	}
	return events, scanner.Err()
}
