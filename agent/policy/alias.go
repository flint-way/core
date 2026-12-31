// Package policy is a compatibility alias for
// github.com/flint-way/core/policy, which was promoted out of the agent
// package so replay/sandbox no longer import agent subpackages.
//
// Deprecated: import github.com/flint-way/core/policy instead.
package policy

import corepolicy "github.com/flint-way/core/policy"

const (
	RiskL0Safe      = corepolicy.RiskL0Safe
	RiskL1Elevated  = corepolicy.RiskL1Elevated
	RiskL2Critical  = corepolicy.RiskL2Critical
	RiskL3Forbidden = corepolicy.RiskL3Forbidden
)

type (
	PolicyDecision = corepolicy.PolicyDecision
	AuditEntry     = corepolicy.AuditEntry
)

var (
	IsFSWriteTool     = corepolicy.IsFSWriteTool
	DefaultRiskyTools = corepolicy.DefaultRiskyTools
	Evaluate          = corepolicy.Evaluate
	EvaluateWithMeta  = corepolicy.EvaluateWithMeta
	EvaluateCommand   = corepolicy.EvaluateCommand
	ParseArgsMap      = corepolicy.ParseArgsMap
	StrArg            = corepolicy.StrArg
	RecordAudit       = corepolicy.RecordAudit
	ReadRecentAudits  = corepolicy.ReadRecentAudits
)
