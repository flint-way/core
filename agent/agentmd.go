package agent

import "github.com/flint-way/core/memory"

var LoadAgentMD = memory.LoadAgentMD

// ComposeSystemPrompt 组装最终系统提示词：默认提示词 + 分层 AGENT.md 指令。
func ComposeSystemPrompt(workDir string) string {
	base := BuildDefaultSystemPrompt(workDir)
	if extra := LoadAgentMD(workDir); extra != "" {
		return base + "\n\n" + extra
	}
	return base
}
