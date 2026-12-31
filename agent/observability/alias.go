// Package observability is a compatibility alias for
// github.com/flint-way/core/observability, which was promoted out of the
// agent package so memory/replay/sandbox no longer import agent subpackages.
//
// Deprecated: import github.com/flint-way/core/observability instead.
package observability

import coreobservability "github.com/flint-way/core/observability"

const (
	DefaultMaxTraceFiles    = coreobservability.DefaultMaxTraceFiles
	MaxTraceDetailBytes     = coreobservability.MaxTraceDetailBytes
	MaxUserPromptTraceBytes = coreobservability.MaxUserPromptTraceBytes
	MaxReasoningTraceBytes  = coreobservability.MaxReasoningTraceBytes
)

type (
	PromptTokensDetails = coreobservability.PromptTokensDetails
	Usage               = coreobservability.Usage
	ToolStat            = coreobservability.ToolStat
	MetricsSnapshot     = coreobservability.MetricsSnapshot
	Metrics             = coreobservability.Metrics
	OTLPConfig          = coreobservability.OTLPConfig
	OTLPStats           = coreobservability.OTLPStats
	OTLPExporter        = coreobservability.OTLPExporter
	TraceEvent          = coreobservability.TraceEvent
)

var (
	NewMetrics          = coreobservability.NewMetrics
	DefaultOTLPConfig   = coreobservability.DefaultOTLPConfig
	OTLPConfigFromEnv   = coreobservability.OTLPConfigFromEnv
	NewOTLPExporter     = coreobservability.NewOTLPExporter
	TruncLong           = coreobservability.TruncLong
	SanitizeDetail      = coreobservability.SanitizeDetail
	SanitizeDetailLimit = coreobservability.SanitizeDetailLimit
	IsSafeTraceID       = coreobservability.IsSafeTraceID
	WriteTraceEvent     = coreobservability.WriteTraceEvent
	PruneOldTraces      = coreobservability.PruneOldTraces
	ListRecentTraces    = coreobservability.ListRecentTraces
	ReadTrace           = coreobservability.ReadTrace
)
