package agent

import (
	"github.com/flint-way/core/agent/observability"
	"github.com/flint-way/core/platform"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultMaxTraceFiles    = observability.DefaultMaxTraceFiles
	maxTraceDetailBytes     = observability.MaxTraceDetailBytes
	maxUserPromptTraceBytes = observability.MaxUserPromptTraceBytes
)

type TraceEvent = observability.TraceEvent

func (a *Agent) traceDir() string {
	if strings.TrimSpace(a.TraceDir) != "" {
		return platform.ExpandHome(a.TraceDir)
	}
	return filepath.Join(platform.ConfigDir(), "traces")
}

func sanitizeTraceDetail(s string) string {
	return observability.SanitizeDetail(s)
}

func sanitizeTraceDetailLimit(s string, maxBytes int) string {
	return observability.SanitizeDetailLimit(s, maxBytes)
}

func isSafeTraceID(id string) bool {
	return observability.IsSafeTraceID(id)
}

// RecordTrace 记录一条脱敏后的运行态轨迹事件到 JSONL 文件（失败静默降级，不阻断主循环）。
func (a *Agent) RecordTrace(ev TraceEvent) {
	if a == nil || a.DisableTrace {
		return
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now()
	}
	if ev.RunID == "" {
		a.ctrlMu.Lock()
		if a.runCtrl != nil {
			ev.RunID = a.runCtrl.runID
		}
		a.ctrlMu.Unlock()
	}
	if ev.SessionID == "" {
		ev.SessionID = a.CurrentSessionID()
	}
	if ev.Type == "user_prompt" {
		ev.Detail = observability.SanitizeDetailLimit(ev.Detail, maxUserPromptTraceBytes)
	} else if ev.Type == "reasoning" {
		ev.Detail = observability.SanitizeDetailLimit(ev.Detail, observability.MaxReasoningTraceBytes)
	} else {
		ev.Detail = observability.SanitizeDetail(ev.Detail)
	}

	observability.WriteTraceEvent(a.traceDir(), ev)

	a.otlpMu.RLock()
	otlp := a.otlpExporter
	a.otlpMu.RUnlock()
	if otlp != nil {
		otlp.Record(ev)
	}

	a.emitEvent(EventTrace, ev)
}

func pruneOldTraces(dir string, maxFiles int) {
	observability.PruneOldTraces(dir, maxFiles)
}

// ListRecentTraces 返回最近的 run_id 列表（按修改时间倒序）。
func (a *Agent) ListRecentTraces(limit int) ([]string, error) {
	return observability.ListRecentTraces(a.traceDir(), limit)
}

// ReadTrace 读取指定 runID 的完整轨迹事件序列。
func (a *Agent) ReadTrace(runID string) ([]TraceEvent, error) {
	return observability.ReadTrace(a.traceDir(), runID)
}
