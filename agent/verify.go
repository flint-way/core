package agent

import (
	"github.com/flint-way/core/sandbox"
)

type VerifyConfig = sandbox.VerifyConfig
type VerifyResult = sandbox.VerifyResult
type Verifier = sandbox.Verifier
type StaticVerifier = sandbox.StaticVerifier
type CommandVerifier = sandbox.CommandVerifier

var (
	NewStaticVerifier = sandbox.NewStaticVerifier
	LoadVerifyConfig  = sandbox.LoadVerifyConfig
)

func describeVerifier(v Verifier) string {
	return sandbox.DescribeVerifier(v)
}

// DescribeVerifier 返回当前验证器的可读描述（命令 + 参数），未配置时返回 "none"。供 bootstrap 日志与 API 使用。
func (a *Agent) DescribeVerifier() string {
	if a == nil {
		return "none"
	}
	return describeVerifier(a.Verifier)
}

// VerifierConfig 返回当前验证器配置（未配置时返回 nil），供 API/UI 展示。
func (a *Agent) VerifierConfig() *VerifyConfig {
	if a == nil || a.Verifier == nil {
		return nil
	}
	if cv, ok := a.Verifier.(*CommandVerifier); ok {
		cfg := cv.Config
		return &cfg
	}
	return &VerifyConfig{Command: describeVerifier(a.Verifier)}
}

// VerifierConfigured 返回是否配置了任何验证器（含非命令型）。
func (a *Agent) VerifierConfigured() bool { return a != nil && a.Verifier != nil }
