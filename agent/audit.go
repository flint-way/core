package agent

import (
	"github.com/flint-way/core/agent/policy"
	"github.com/flint-way/core/platform"
	"path/filepath"
)

type AuditEntry = policy.AuditEntry

func (a *Agent) auditPath() string {
	if a.AuditLogPath != "" {
		return a.AuditLogPath
	}
	return filepath.Join(platform.ConfigDir(), "audit.jsonl")
}

// RecordAudit 将一条安全决策写入 JSONL 审计日志（自动脱敏密钥并支持超限轮转，失败不阻断主流程）。
func (a *Agent) RecordAudit(toolName, tier, decision, reason, args string) {
	policy.RecordAudit(a.auditPath(), a.Profile, a.CurrentSessionID(), toolName, tier, decision, reason, args)
}

// ReadRecentAudits 读取最近 limit 条审计日志（按从新到旧返回）。
func (a *Agent) ReadRecentAudits(limit int) ([]AuditEntry, error) {
	return policy.ReadRecentAudits(a.auditPath(), limit)
}
