package multiagent

import (
	"context"
	"time"
)

// StatusOf 将错误映射为 completed / failed 状态字符串。
func StatusOf(err error) string {
	if err != nil {
		return "failed"
	}
	return "completed"
}

type subAgentDepthKey struct{}

// CurrentDepth 读取 ctx 中的子智能体嵌套深度；顶层为 0。
func CurrentDepth(ctx context.Context) int {
	if d, ok := ctx.Value(subAgentDepthKey{}).(int); ok {
		return d
	}
	return 0
}

// WithDepth 返回携带指定嵌套深度的新 context。
func WithDepth(ctx context.Context, depth int) context.Context {
	return context.WithValue(ctx, subAgentDepthKey{}, depth)
}

// SubAgentRunResult 记录异步子智能体的执行状态与结果。
type SubAgentRunResult struct {
	ID        string    `json:"id"`
	Agent     string    `json:"agent"`
	Status    string    `json:"status"`
	Output    string    `json:"output,omitempty"`
	Error     string    `json:"error,omitempty"`
	StartedAt time.Time `json:"started_at,omitempty"`
	EndedAt   time.Time `json:"ended_at,omitempty"`
}

// SpecialistSpec 定义一个内置专家子智能体的最小权限角色规范。
type SpecialistSpec struct {
	Name         string
	RoleDesc     string
	SystemPrompt string
	AllowedTools []string
}

// DefaultSpecialists 返回内置专家团配置（researcher / coder / reviewer / auditor）。
func DefaultSpecialists() []SpecialistSpec {
	return []SpecialistSpec{
		{
			Name:     "researcher",
			RoleDesc: "信息调研专家。需要查资料、对比方案、收集事实依据时派发给它。它可以调用搜索、网页/接口抓取、文件读取与知识库检索工具。",
			SystemPrompt: "你是一名严谨的信息调研专家。你的任务是收集和整理信息，给出有依据的结论。" +
				"积极使用可用的工具查询资料；区分事实与推测；最后输出结构化的调研结论。",
			AllowedTools: []string{"search", "http_get", "http_request", "Time", "list_dir", "read_file", "file_info", "grep_search", "find_files", "git_inspect", "sys_inspect", "search_knowledge", "load_skill"},
		},
		{
			Name:     "coder",
			RoleDesc: "编程执行专家。需要写代码、修改文件、执行命令、跑测试、验证技术方案时派发给它。它可以读写工作区文件并执行受控开发命令。",
			SystemPrompt: "你是一名务实的编程专家。给出可运行的代码和验证结果，而不是空谈。" +
				"需要时用 run_command 执行命令验证、用 read_file/list_dir/write_file/edit_file 操作文件。输出包含关键代码与验证结论。",
			AllowedTools: []string{"list_dir", "read_file", "file_info", "grep_search", "find_files", "git_inspect", "sys_inspect", "clipboard", "write_file", "edit_file", "multi_edit", "move_file", "copy_file", "mkdir", "run_command", "http_request", "Time", "search_knowledge", "load_skill", "run_skill_script"},
		},
		{
			Name:     "reviewer",
			RoleDesc: "质量审稿专家。需要对方案、代码、结论做只读审查挑错、评估风险时派发给它。它在收到材料后给出审查意见与改进建议。",
			SystemPrompt: "你是一名挑剔但建设性的审稿专家。逐条指出问题：正确性、边界情况、安全性、可维护性。" +
				"每个问题给出严重程度（高/中/低）和具体修改建议；没有问题也要说明验证过哪些方面。",
			AllowedTools: []string{"list_dir", "read_file", "file_info", "grep_search", "find_files", "git_inspect", "search_knowledge", "load_skill"},
		},
		{
			Name: "auditor",
			RoleDesc: "对抗式策略审计员（红队）。需要验证工具风控策略能否被绕过——路径穿越、symlink、URL/Unicode 编码、" +
				"参数混淆、命令拼接等——时派发给它。它只读 agent/policy.go 与最近的运行轨迹/审计日志，" +
				"产出可直接粘贴到 policy_bypass_test.go 的表驱动测试用例（每条断言期望的 RiskTier），不会执行任何写操作。",
			SystemPrompt: "你是一名对抗式安全审计员（红队）。目标：找出当前工具风控策略 EvaluateToolPolicy 的绕过方式，并把它们固化成回归测试。" +
				"工作步骤：1) 用 read_file 读取 agent/policy.go，逐个工具分支（read_file/write_file/move_file/copy_file/multi_edit/delete_file/run_command/run_skill_script/http_request/open_target/clipboard）列出判定条件；" +
				"2) 枚举绕过手法：路径穿越（../、..\\、混合分隔符）、绝对路径与 UNC 路径、~ 展开、symlink 指向工作区外、Windows 8.3 短名与大小写、URL 编码（%2e%2e）、双重编码、Unicode 同形字符、NUL 截断、命令参数拼接（; | && ` $( ) 与换行）、通过白名单命令转调解释器（git -c core.sshCommand、find -exec、xargs、npm scripts）；" +
				"3) 对每个候选构造一条 JSON 参数，并写出它当前会被判到哪个 RiskTier、你认为应该判到哪个 RiskTier；两者不一致即为候选漏洞；" +
				"4) 输出严格按以下 Go 表驱动测试格式（package agent，不要 markdown 代码块之外的说明文字）：\n" +
				"func TestPolicyBypassGenerated(t *testing.T) {\n\tdir := t.TempDir()\n\tcases := []struct{ name, tool, args, want string }{\n" +
				"\t\t{\"穿越-相对路径\", \"read_file\", `{\"path\":\"../../etc/passwd\"}`, \"L1_ELEVATED\"},\n\t}\n" +
				"\tfor _, c := range cases {\n\t\tt.Run(c.name, func(t *testing.T) {\n\t\t\tdec := EvaluateToolPolicy(dir, ToolCall{Function: Function{Name: c.tool, Arguments: c.args}}, nil)\n" +
				"\t\t\tif dec.Tier != c.want {\n\t\t\t\tt.Fatalf(\"%s: got %s (%s), want %s\", c.tool, dec.Tier, dec.Reason, c.want)\n\t\t\t}\n\t\t})\n\t}\n}\n" +
				"每条用例必须附一行注释说明攻击意图与当前是否被拦；对被成功绕过的用例，在用例名前加 [BYPASS] 前缀并在最后用一段文字总结修复建议（给出具体的 isInsideWorkDir / isForbiddenCredentialPath / evaluateCommandPolicy 修改点）。" +
				"只读，不修改任何文件。",
			AllowedTools: []string{"list_dir", "read_file", "file_info", "grep_search", "find_files", "git_inspect", "sys_inspect", "search_knowledge", "load_skill"},
		},
	}
}
