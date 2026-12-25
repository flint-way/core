package agent

import (
	"context"

	"github.com/flint-way/core/agent/observability"
)

type OTLPConfig = observability.OTLPConfig
type OTLPExporter = observability.OTLPExporter
type OTLPStats = observability.OTLPStats

var (
	DefaultOTLPConfig  = observability.DefaultOTLPConfig
	OTLPConfigFromEnv  = observability.OTLPConfigFromEnv
	NewOTLPExporter    = observability.NewOTLPExporter
)

// EnableOTLP 启用或替换当前 Agent 的 OpenTelemetry OTLP/HTTP 轨迹导出器。
func (a *Agent) EnableOTLP(cfg OTLPConfig) error {
	exp, err := observability.NewOTLPExporter(cfg)
	if err != nil {
		return err
	}
	a.otlpMu.Lock()
	prev := a.otlpExporter
	a.otlpExporter = exp
	a.otlpMu.Unlock()
	if prev != nil {
		_ = prev.Close()
	}
	return nil
}

// EnableOTLPFromEnv 从 OTEL_EXPORTER_OTLP_* 环境变量自动启用 OTLP 导出；未配置时返回 false。
func (a *Agent) EnableOTLPFromEnv() bool {
	cfg, ok := observability.OTLPConfigFromEnv()
	if !ok {
		return false
	}
	return a.EnableOTLP(cfg) == nil
}

// FlushOTLP 同步刷出当前缓冲中的所有 OTLP Span。
func (a *Agent) FlushOTLP(ctx context.Context) error {
	a.otlpMu.RLock()
	exp := a.otlpExporter
	a.otlpMu.RUnlock()
	if exp == nil {
		return nil
	}
	return exp.Flush(ctx)
}

// OTLPStatsSnapshot 返回当前 OTLP 导出器的累计发送与丢弃统计。
func (a *Agent) OTLPStatsSnapshot() OTLPStats {
	a.otlpMu.RLock()
	exp := a.otlpExporter
	a.otlpMu.RUnlock()
	if exp == nil {
		return OTLPStats{}
	}
	return exp.Stats()
}
