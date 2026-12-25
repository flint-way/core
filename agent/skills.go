package agent

import (
	"strings"

	"github.com/flint-way/core/memory"
)

const skillL1Marker = memory.SkillL1Marker

type SkillMeta = memory.SkillMeta
type SkillRegistry = memory.SkillRegistry
type LoadSkillTool = memory.LoadSkillTool
type RunSkillScriptTool = memory.RunSkillScriptTool

var DiscoverSkills = memory.DiscoverSkills

// EnableSkills 扫描并启用渐进式技能目录（注册 load_skill 与 run_skill_script 工具并向 SystemPrompt 注入精简 L1 目录）。
func (a *Agent) EnableSkills() int {
	reg := DiscoverSkills(a.WorkDir)
	a.Skills = reg
	if reg.Count() == 0 {
		return 0
	}
	if a.registry != nil {
		if _, err := a.registry.GetTool("load_skill"); err != nil {
			_ = a.Register(&LoadSkillTool{Registry: reg})
		}
		if _, err := a.registry.GetTool("run_skill_script"); err != nil {
			_ = a.Register(&RunSkillScriptTool{Registry: reg, WorkDir: a.WorkDir})
		}
	}
	indexBlock := reg.FormatL1Index()
	if indexBlock != "" && !strings.Contains(a.SystemPrompt, skillL1Marker) {
		newPrompt := strings.TrimRight(a.SystemPrompt, "\n") + "\n\n" + indexBlock
		_ = a.SetSystemPrompt(newPrompt)
	}
	return reg.Count()
}
