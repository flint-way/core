package policy

import (
	"bufio"
	"encoding/json"
	"github.com/flint-way/core/agent/observability"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// AuditEntry 记录每次受控工具调用的安全审计日志。
type AuditEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Profile   string    `json:"profile,omitempty"`
	SessionID string    `json:"session_id,omitempty"`
	Tool      string    `json:"tool"`
	Tier      string    `json:"tier"`
	Decision  string    `json:"decision"` // allowed | denied | forbidden
	Reason    string    `json:"reason,omitempty"`
	Arguments string    `json:"arguments,omitempty"`
}

const maxAuditFileBytes = 5 * 1024 * 1024

var auditFileMu sync.Mutex

// RecordAudit 将一条安全决策写入指定路径的 JSONL 审计日志（自动脱敏密钥并支持超限轮转）。
func RecordAudit(auditPath, profile, sessionID, toolName, tier, decision, reason, args string) {
	if auditPath == "" {
		return
	}
	entry := AuditEntry{
		Timestamp: time.Now(),
		Profile:   profile,
		SessionID: sessionID,
		Tool:      toolName,
		Tier:      tier,
		Decision:  decision,
		Reason:    observability.SanitizeDetail(reason),
		Arguments: observability.SanitizeDetail(args),
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return
	}

	auditFileMu.Lock()
	defer auditFileMu.Unlock()
	_ = os.MkdirAll(filepath.Dir(auditPath), 0o755)
	if info, statErr := os.Stat(auditPath); statErr == nil && info.Size() >= maxAuditFileBytes {
		backup := auditPath + ".1"
		_ = os.Remove(backup)
		_ = os.Rename(auditPath, backup)
	}
	f, err := os.OpenFile(auditPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = f.Write(append(line, '\n'))
	_ = f.Close()
}

// ReadRecentAudits 读取最近 limit 条审计日志（按从新到旧返回）。
func ReadRecentAudits(auditPath string, limit int) ([]AuditEntry, error) {
	if limit <= 0 {
		limit = 20
	}
	auditFileMu.Lock()
	defer auditFileMu.Unlock()

	f, err := os.Open(auditPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	var all []AuditEntry
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 16*1024), 512*1024)
	for scanner.Scan() {
		var e AuditEntry
		if err := json.Unmarshal(scanner.Bytes(), &e); err == nil {
			all = append(all, e)
		}
	}
	if len(all) > limit {
		all = all[len(all)-limit:]
	}
	for i, j := 0, len(all)-1; i < j; i, j = i+1, j-1 {
		all[i], all[j] = all[j], all[i]
	}
	return all, nil
}
