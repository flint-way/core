package agent

import (
	"github.com/flint-way/core/agent/policy"
	"github.com/flint-way/core/tool"
)

const (
	RiskL0Safe      = policy.RiskL0Safe
	RiskL1Elevated  = policy.RiskL1Elevated
	RiskL2Critical  = policy.RiskL2Critical
	RiskL3Forbidden = policy.RiskL3Forbidden
)

type PolicyDecision = policy.PolicyDecision

// EvaluateToolPolicy 按“工具 + 参数作用域（路径/命令）”判定四级风险。
func EvaluateToolPolicy(workDir string, call ToolCall, customRisky map[string]bool) PolicyDecision {
	return policy.Evaluate(workDir, call.Function.Name, call.Function.Arguments, customRisky)
}

// EvaluateToolPolicyWithMeta 结合工具元数据与参数作用域判定四级风险。
func EvaluateToolPolicyWithMeta(workDir string, call ToolCall, meta *tool.ToolMetadata, customRisky map[string]bool) PolicyDecision {
	return policy.EvaluateWithMeta(workDir, call.Function.Name, call.Function.Arguments, meta, customRisky)
}

func evaluateCommandPolicy(cmd, cmdArgs string) PolicyDecision {
	return policy.EvaluateCommand(cmd, cmdArgs)
}

func parseArgsMap(raw string) map[string]interface{} {
	return policy.ParseArgsMap(raw)
}

func strArg(m map[string]interface{}, key string) string {
	return policy.StrArg(m, key)
}
