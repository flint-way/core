package agent

import "github.com/flint-way/core/sandbox"

const (
	defaultToolCacheTTL        = sandbox.DefaultToolCacheTTL
	defaultToolCacheMaxEntries = sandbox.DefaultToolCacheMaxEntries
)

type ToolCacheStats = sandbox.ToolCacheStats
type ToolCache = sandbox.ToolCache

var NewToolCache = sandbox.NewToolCache

// ToolCacheStats 返回 Agent 只读工具缓存的统计信息。
func (a *Agent) ToolCacheStats() ToolCacheStats {
	if a.ToolCache == nil {
		return ToolCacheStats{}
	}
	return a.ToolCache.Stats()
}
