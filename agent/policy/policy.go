package policy

import (
	"encoding/json"
	"fmt"
	"github.com/flint-way/core/platform"
	"github.com/flint-way/core/tool"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	// RiskL0Safe 安全只读操作，自动放行。
	RiskL0Safe = "L0_SAFE"
	// RiskL1Elevated 可控高风险：Ask 需审批（可记住）、Auto 自动放行、ReadOnly 拦截。
	RiskL1Elevated = "L1_ELEVATED"
	// RiskL2Critical 极高危操作：即使 Auto 模式也强制逐次审批，禁止记住。
	RiskL2Critical = "L2_CRITICAL"
	// RiskL3Forbidden 绝对禁区：任何模式均硬拦截。
	RiskL3Forbidden = "L3_FORBIDDEN"
)

// PolicyDecision 描述单次工具调用的风控判定结果。
type PolicyDecision struct {
	Tier              string `json:"tier"`
	Reason            string `json:"reason"`
	AllowSessionTrust bool   `json:"allow_session_trust"`
	ScopeKey          string `json:"scope_key,omitempty"`
}

var fsWriteTools = map[string]bool{
	"write_file":  true,
	"edit_file":   true,
	"multi_edit":  true,
	"move_file":   true,
	"copy_file":   true,
	"delete_file": true,
	"mkdir":       true,
}

// IsFSWriteTool 判断工具名是否属于内置文件系统写/删/改类工具（单一真源）。
func IsFSWriteTool(name string) bool {
	return fsWriteTools[name]
}

// DefaultRiskyTools 返回默认需要风险管控的工具集合副本。
func DefaultRiskyTools() map[string]bool {
	out := make(map[string]bool, len(fsWriteTools)+2)
	for k, v := range fsWriteTools {
		out[k] = v
	}
	out["run_command"] = true
	out["open_target"] = true
	return out
}

// Evaluate 按“工具 + 参数作用域（路径/命令）”判定四级风险。
func Evaluate(workDir, name, rawArgs string, customRisky map[string]bool) PolicyDecision {
	return EvaluateWithMeta(workDir, name, rawArgs, nil, customRisky)
}

// EvaluateWithMeta 结合工具可选元数据与参数作用域判定四级风险。
// 未声明只读元数据的未知工具与外部 MCP 工具默认按 L1_ELEVATED 管控。
func EvaluateWithMeta(workDir, name, rawArgs string, meta *tool.ToolMetadata, customRisky map[string]bool) PolicyDecision {
	args := ParseArgsMap(rawArgs)

	switch name {
	case "read_file", "list_dir", "grep_search", "find_files", "file_info":
		p := StrArg(args, "path")
		if isForbiddenCredentialPath(p) {
			return PolicyDecision{
				Tier:   RiskL3Forbidden,
				Reason: "禁止读取私钥或核心系统凭据路径",
			}
		}
		if name == "read_file" && isSensitiveEnvOrSecretFile(p) {
			return PolicyDecision{
				Tier:   RiskL2Critical,
				Reason: "读取敏感环境变量/密钥文件，需强制逐次审批",
			}
		}
		if p != "" && !isInsideWorkDir(workDir, p) {
			return PolicyDecision{
				Tier:              RiskL1Elevated,
				Reason:            "访问工作区以外的本机路径",
				AllowSessionTrust: true,
				ScopeKey:          name + ":outside",
			}
		}
		return PolicyDecision{Tier: RiskL0Safe, Reason: "工作区内只读操作"}

	case "write_file", "edit_file", "mkdir":
		p := StrArg(args, "path")
		if isForbiddenCredentialPath(p) {
			return PolicyDecision{
				Tier:   RiskL3Forbidden,
				Reason: "禁止修改私钥或核心系统凭据路径",
			}
		}
		if p != "" && !isInsideWorkDir(workDir, p) {
			return PolicyDecision{
				Tier:   RiskL2Critical,
				Reason: "在工作区以外写入或修改文件，需强制逐次审批",
			}
		}
		return PolicyDecision{
			Tier:              RiskL1Elevated,
			Reason:            "工作区内文件写入/修改",
			AllowSessionTrust: true,
			ScopeKey:          name + ":workspace",
		}

	case "move_file":
		src := StrArg(args, "source")
		dst := StrArg(args, "destination")
		if isForbiddenCredentialPath(src) || isForbiddenCredentialPath(dst) {
			return PolicyDecision{
				Tier:   RiskL3Forbidden,
				Reason: "禁止移动或覆盖私钥及核心系统凭据路径",
			}
		}
		if (src != "" && !isInsideWorkDir(workDir, src)) || (dst != "" && !isInsideWorkDir(workDir, dst)) {
			return PolicyDecision{
				Tier:   RiskL2Critical,
				Reason: "跨出工作区边界移动或重命名文件，需强制逐次审批",
			}
		}
		return PolicyDecision{
			Tier:              RiskL1Elevated,
			Reason:            "工作区内文件移动/重命名",
			AllowSessionTrust: true,
			ScopeKey:          "move_file:workspace",
		}

	case "copy_file":
		src := StrArg(args, "source")
		dst := StrArg(args, "destination")
		if isForbiddenCredentialPath(src) || isForbiddenCredentialPath(dst) {
			return PolicyDecision{
				Tier:   RiskL3Forbidden,
				Reason: "禁止复制私钥或核心系统凭据路径",
			}
		}
		if isSensitiveEnvOrSecretFile(src) || (dst != "" && !isInsideWorkDir(workDir, dst)) {
			return PolicyDecision{
				Tier:   RiskL2Critical,
				Reason: "复制敏感环境变量文件或向工作区外复制，需强制逐次审批",
			}
		}
		return PolicyDecision{
			Tier:              RiskL1Elevated,
			Reason:            "工作区内文件复制",
			AllowSessionTrust: true,
			ScopeKey:          "copy_file:workspace",
		}

	case "multi_edit":
		paths := multiEditPaths(args)
		for _, p := range paths {
			if isForbiddenCredentialPath(p) {
				return PolicyDecision{
					Tier:   RiskL3Forbidden,
					Reason: "禁止批量修改私钥或核心系统凭据路径",
				}
			}
		}
		for _, p := range paths {
			if p != "" && !isInsideWorkDir(workDir, p) {
				return PolicyDecision{
					Tier:   RiskL2Critical,
					Reason: "批量编辑包含工作区以外的文件，需强制逐次审批",
				}
			}
		}
		return PolicyDecision{
			Tier:              RiskL1Elevated,
			Reason:            "工作区内跨文件批量编辑",
			AllowSessionTrust: true,
			ScopeKey:          "multi_edit:workspace",
		}

	case "http_request":
		method := strings.ToUpper(strings.TrimSpace(StrArg(args, "method")))
		if method == "" || method == "GET" || method == "HEAD" || method == "OPTIONS" {
			return PolicyDecision{Tier: RiskL0Safe, Reason: "只读 HTTP 请求"}
		}
		return PolicyDecision{
			Tier:              RiskL1Elevated,
			Reason:            "发起带副作用的 HTTP 请求: " + method,
			AllowSessionTrust: true,
			ScopeKey:          "http_request:write",
		}

	case "delete_file":
		p := StrArg(args, "path")
		if isForbiddenCredentialPath(p) {
			return PolicyDecision{
				Tier:   RiskL3Forbidden,
				Reason: "禁止删除系统或凭据关键文件",
			}
		}
		return PolicyDecision{
			Tier:   RiskL2Critical,
			Reason: "删除文件属于不可逆操作，需强制逐次审批",
		}

	case "run_command", "run_background_task":
		cmd := strings.TrimSpace(StrArg(args, "command"))
		cmdArgs := strings.TrimSpace(StrArg(args, "args"))
		dec := EvaluateCommand(cmd, cmdArgs)
		if bypass, ok := args["bypass_sandbox"].(bool); ok && bypass && dec.Tier != RiskL3Forbidden {
			if dec.Tier == RiskL0Safe {
				dec.Tier = RiskL1Elevated
				dec.AllowSessionTrust = true
				dec.ScopeKey = name + ":bypass_sandbox"
			}
			dec.Reason += "（申请绕过沙箱执行）"
		}
		return dec

	case "manage_task":
		act := strings.ToLower(strings.TrimSpace(StrArg(args, "action")))
		if act == "list" || act == "status" || act == "" {
			return PolicyDecision{Tier: RiskL0Safe, Reason: "查询后台任务状态与日志"}
		}
		return PolicyDecision{
			Tier:              RiskL1Elevated,
			Reason:            "向后台任务发送输入或终止任务",
			AllowSessionTrust: true,
			ScopeKey:          "manage_task:" + act,
		}

	case "exit_plan_mode", "ask_user_question":
		return PolicyDecision{Tier: RiskL0Safe, Reason: "交互式规划审批或结构化澄清"}

	case "git_inspect", "sys_inspect", "http_get", "search", "Time",
		"update_steps", "todo_write", "load_skill", "search_tools",
		"search_knowledge", "remember_lesson", "recall_lessons",
		"delegate_task", "spawn_subagent":
		return PolicyDecision{Tier: RiskL0Safe, Reason: "内置只读或受控编排工具"}

	case "open_target":
		return PolicyDecision{
			Tier:   RiskL2Critical,
			Reason: "调用系统默认程序打开外部文件或 URL",
		}

	case "clipboard":
		if strings.EqualFold(StrArg(args, "action"), "write") {
			return PolicyDecision{
				Tier:   RiskL2Critical,
				Reason: "写入系统剪贴板需逐次审批",
			}
		}
		return PolicyDecision{Tier: RiskL0Safe, Reason: "读取系统剪贴板"}

	case "run_skill_script":
		skillName := strings.TrimSpace(StrArg(args, "name"))
		script := strings.TrimSpace(StrArg(args, "script"))
		if strings.Contains(script, "..") || filepath.IsAbs(script) {
			return PolicyDecision{
				Tier:   RiskL3Forbidden,
				Reason: "禁止通过路径穿越或绝对路径执行技能脚本",
			}
		}
		return PolicyDecision{
			Tier:              RiskL1Elevated,
			Reason:            fmt.Sprintf("执行技能脚本 %s/%s", skillName, script),
			AllowSessionTrust: true,
			ScopeKey:          "run_skill_script:" + skillName,
		}
	}

	if customRisky != nil && customRisky[name] {
		return PolicyDecision{
			Tier:              RiskL1Elevated,
			Reason:            "工具在自定义高风险名单中",
			AllowSessionTrust: true,
			ScopeKey:          name,
		}
	}
	if meta != nil {
		if meta.DefaultTier != "" {
			return PolicyDecision{
				Tier:              meta.DefaultTier,
				Reason:            "按工具声明的默认风险等级管控",
				AllowSessionTrust: meta.DefaultTier == RiskL1Elevated,
				ScopeKey:          name,
			}
		}
		if meta.ReadOnly && !meta.SideEffect {
			return PolicyDecision{Tier: RiskL0Safe, Reason: "工具声明为只读无副作用"}
		}
		if meta.SideEffect || meta.MutatesFS {
			return PolicyDecision{
				Tier:              RiskL1Elevated,
				Reason:            "工具声明具有外部或文件副作用",
				AllowSessionTrust: true,
				ScopeKey:          name,
			}
		}
	}
	return PolicyDecision{
		Tier:              RiskL1Elevated,
		Reason:            "未知或外部工具默认需审批（未声明只读元数据）",
		AllowSessionTrust: true,
		ScopeKey:          name,
	}
}

// EvaluateCommand 对终端命令进行四级风险判定。
func EvaluateCommand(cmd, cmdArgs string) PolicyDecision {
	bin := strings.TrimSpace(cmd)
	if fields := strings.Fields(bin); len(fields) > 0 {
		bin = fields[0]
	}
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(bin), ".exe"))
	full := strings.ToLower(strings.TrimSpace(cmd + " " + cmdArgs))

	switch base {
	case "format", "mkfs", "fdisk", "diskpart", "shutdown", "reboot", "halt", "poweroff", "sudo", "runas", "su":
		return PolicyDecision{
			Tier:   RiskL3Forbidden,
			Reason: "高危系统管理或提权命令已被硬拦截: " + base,
		}
	}
	forbiddenPatterns := []string{
		"rm -rf /", "rm -rf /*", "rm -fr /", "dd if=", ":(){:|:&};:",
		"remove-item c:\\", "del /f /s /q c:\\", "rd /s /q c:\\",
		"| sh", "| bash", "| zsh", "| iex", "invoke-expression",
	}
	for _, pat := range forbiddenPatterns {
		if strings.Contains(full, pat) {
			return PolicyDecision{
				Tier:   RiskL3Forbidden,
				Reason: "检测到危险破坏或远程执行模式: " + pat,
			}
		}
	}

	switch base {
	case "powershell", "pwsh", "cmd", "sh", "bash", "zsh", "python", "python3", "node":
		return PolicyDecision{
			Tier:   RiskL2Critical,
			Reason: "调用通用 Shell/脚本解释器，需强制逐次审批",
		}
	}
	if base == "git" && (strings.Contains(full, " push") || strings.Contains(full, "reset --hard") || strings.Contains(full, "clean -fd")) {
		return PolicyDecision{
			Tier:   RiskL2Critical,
			Reason: "执行远程推送或强力重置 Git 操作，需强制逐次审批",
		}
	}

	scope := "run_command:" + base
	return PolicyDecision{
		Tier:              RiskL1Elevated,
		Reason:            "执行终端命令: " + base,
		AllowSessionTrust: true,
		ScopeKey:          scope,
	}
}

// ParseArgsMap 解析工具 JSON 参数为 map。
func ParseArgsMap(raw string) map[string]interface{} {
	var m map[string]interface{}
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &m)
	}
	return m
}

// StrArg 从参数 map 中提取字符串字段。
func StrArg(m map[string]interface{}, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

func multiEditPaths(args map[string]interface{}) []string {
	if args == nil {
		return nil
	}
	rawFiles, ok := args["files"].([]interface{})
	if !ok || len(rawFiles) == 0 {
		if p := StrArg(args, "path"); p != "" {
			return []string{p}
		}
		return nil
	}
	out := make([]string, 0, len(rawFiles))
	for _, item := range rawFiles {
		m, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		if p := StrArg(m, "path"); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// isWindowsAbsPath 识别 Windows 绝对路径（盘符 X:\、X:/ 或 UNC \\host\share）。
// 非 Windows 上 filepath 不认这类路径，会把 C:\Windows\win.ini 当工作区内相对
// 文件名拼进去，导致策略判定（及跨机回放 Windows 审计）把区外访问误判为区内。
func isWindowsAbsPath(p string) bool {
	if strings.HasPrefix(p, `\\`) {
		return true
	}
	return len(p) >= 3 &&
		((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) &&
		p[1] == ':' && (p[2] == '\\' || p[2] == '/')
}

func isInsideWorkDir(workDir, p string) bool {
	if strings.TrimSpace(p) == "" {
		return true
	}
	if runtime.GOOS != "windows" && isWindowsAbsPath(p) {
		return false
	}
	p = platform.ExpandHome(p)
	if workDir == "" {
		var err error
		workDir, err = os.Getwd()
		if err != nil {
			return false
		}
	}
	absRoot, err := filepath.Abs(workDir)
	if err != nil {
		return false
	}
	var targetAbs string
	if filepath.IsAbs(p) {
		targetAbs, err = filepath.Abs(p)
	} else {
		targetAbs, err = filepath.Abs(filepath.Join(absRoot, p))
	}
	if err != nil {
		return false
	}
	return platform.IsSubPath(absRoot, targetAbs)
}

func isForbiddenCredentialPath(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	// 手动把反斜杠归一为斜杠：filepath.ToSlash 在非 Windows 上不转换 \，
	// C:\Windows\System32\config\SAM 这类路径的标记会匹配不上。
	norm := strings.ToLower(strings.ReplaceAll(platform.ExpandHome(p), `\`, "/"))
	forbiddenMarkers := []string{
		"/.ssh/id_",
		"/.ssh/pem",
		"/.aws/credentials",
		"/.gnupg/",
		"/etc/shadow",
		"/etc/sudoers",
		"/windows/system32/config/sam",
	}
	for _, m := range forbiddenMarkers {
		if strings.Contains(norm, m) {
			return true
		}
	}
	return false
}

func isSensitiveEnvOrSecretFile(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(p, `\`, "/")))
	if base == ".env" || strings.HasPrefix(base, ".env.") {
		return true
	}
	for _, kw := range []string{"secret", "credential", "private_key", "id_rsa", "id_ed25519"} {
		if strings.Contains(base, kw) {
			return true
		}
	}
	return false
}
