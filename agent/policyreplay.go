package agent

import (
	"fmt"

	"github.com/flint-way/core/replay"
)

type PolicyReplayChange = replay.PolicyReplayChange

const (
	PolicyReplayTightened = replay.PolicyReplayTightened
	PolicyReplayRelaxed   = replay.PolicyReplayRelaxed
	PolicyReplayUnchanged = replay.PolicyReplayUnchanged
)

type PolicyReplayDiff = replay.PolicyReplayDiff
type PolicyReplayReport = replay.PolicyReplayReport

var (
	FormatPolicyReplayReport = replay.FormatPolicyReplayReport
	tierDelta                = replay.TierDelta
	tierRank                 = replay.TierRank
)

// ReplayPolicyHistory 把 audit.jsonl（含轮转后的 .1 备份）里的全部历史工具调用重新过一遍当前策略。
func (a *Agent) ReplayPolicyHistory() (*PolicyReplayReport, error) {
	if a == nil {
		return nil, fmt.Errorf("agent is nil")
	}
	return replay.ReplayAuditPolicy(a.auditPath(), a.WorkDir, a.riskyToolsSnapshot())
}
