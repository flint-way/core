package agent

import "github.com/goagent/core/agent/observability"

type PromptTokensDetails = observability.PromptTokensDetails
type Usage = observability.Usage
type ToolStat = observability.ToolStat
type MetricsSnapshot = observability.MetricsSnapshot
type Metrics = observability.Metrics

var NewMetrics = observability.NewMetrics
