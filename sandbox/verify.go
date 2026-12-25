package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/charmbracelet/log"
	"github.com/flint-way/core/agent/observability"
)

// maxVerifyOutputBytes 验证命令输出回灌上下文/审计前的截断上限。
const maxVerifyOutputBytes = 8000

// VerifyConfig 为 .flintway/verify.json 的配置结构：由人（而非模型）声明的项目级验证命令，
// 作为预演提交（CommitStaged）的事务后置条件。
//
//	{
//	  "command": "go",           // 必填：可执行程序名（不经 shell 解释）
//	  "args":    "test ./... -count=1",  // 可选：参数字符串，按引号规则拆分
//	  "cwd":     "",             // 可选：相对工作区的子目录
//	  "timeout": "120s",         // 可选：单次验证超时，默认 120s
//	  "on_fail": "rollback"      // 可选：rollback（默认，回滚本次提交的全部文件）| keep（只报告不回滚）
//	}
type VerifyConfig struct {
	Command string `json:"command"`
	Args    string `json:"args,omitempty"`
	Cwd     string `json:"cwd,omitempty"`
	Timeout string `json:"timeout,omitempty"`
	OnFail  string `json:"on_fail,omitempty"`
}

// VerifyResult 描述一次验证命令的执行结果。
type VerifyResult struct {
	Configured bool   `json:"configured"`
	Command    string `json:"command,omitempty"`
	OK         bool   `json:"ok"`
	ExitCode   int    `json:"exit_code,omitempty"`
	DurationMs int64  `json:"duration_ms"`
	Output     string `json:"output,omitempty"`
	TimedOut   bool   `json:"timed_out,omitempty"`
	Err        string `json:"err,omitempty"`
}

// Verifier 是预演提交后的验证器抽象：Core 只依赖此接口，具体命令执行由 CommandVerifier 提供，
// 测试可注入 fake 实现。
type Verifier interface {
	Verify(ctx context.Context, workDir string) VerifyResult
}

// StaticVerifier 固定结论的验证器：用于测试与其他桥接（如外部 CI 结果回填）。
// ok=true 直接通过；ok=false 以给定 output 作为失败输出。
type StaticVerifier struct {
	OK     bool
	Output string
}

// NewStaticVerifier 构造固定结论验证器。
func NewStaticVerifier(ok bool, output string) *StaticVerifier {
	return &StaticVerifier{OK: ok, Output: output}
}

// Verify 返回预设结论。
func (s *StaticVerifier) Verify(_ context.Context, _ string) VerifyResult {
	return VerifyResult{Configured: true, Command: "static", OK: s.OK, ExitCode: map[bool]int{true: 0, false: 1}[s.OK], Output: s.Output}
}

// RollbackOnFail StaticVerifier 默认失败即回滚。
func (s *StaticVerifier) RollbackOnFail() bool { return true }

// CommandVerifier 按 VerifyConfig 在工作区内执行项目自带的验证命令（go test / npm test / cargo test …）。
// 命令直接 exec（不经 shell 解释），参数按与 run_command 相同的引号规则拆分。
type CommandVerifier struct {
	Config VerifyConfig
}

// LoadVerifyConfig 按项目 <workDir>/.flintway/verify.json → 全局 ~/.flintway/verify.json 顺序加载；
// 项目级优先。两者都不存在时返回 nil（表示未配置验证，CommitStaged 行为与之前完全一致）。
func LoadVerifyConfig(workDir string) *VerifyConfig {
	var paths []string
	if strings.TrimSpace(workDir) != "" {
		paths = append(paths, filepath.Join(workDir, ".flintway", "verify.json"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		paths = append(paths, filepath.Join(home, ".flintway", "verify.json"))
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var cfg VerifyConfig
		if err := json.Unmarshal(data, &cfg); err != nil {
			log.Warn("解析 verify.json 失败，已跳过", "path", p, "err", err)
			continue
		}
		if strings.TrimSpace(cfg.Command) == "" {
			continue
		}
		return &cfg
	}
	return nil
}

// timeout 解析配置中的超时，非法或为空时回退 120s；"0" 表示不限。
func (c *VerifyConfig) timeout() time.Duration {
	raw := strings.TrimSpace(c.Timeout)
	if raw == "" {
		return 120 * time.Second
	}
	if raw == "0" {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 120 * time.Second
	}
	return d
}

// RollbackOnFail 返回验证失败时是否回滚（默认 true；仅 on_fail="keep" 时不回滚）。
func (c *VerifyConfig) RollbackOnFail() bool {
	return !strings.EqualFold(strings.TrimSpace(c.OnFail), "keep")
}

// Verify 执行验证命令并返回结果。退出码 0 为通过；超时、找不到程序、非零退出均为失败。
func (v *CommandVerifier) Verify(ctx context.Context, workDir string) VerifyResult {
	cfg := v.Config
	res := VerifyResult{Configured: true, Command: strings.TrimSpace(cfg.Command)}

	workDir = strings.TrimSpace(workDir)
	if workDir == "" {
		if cwd, err := os.Getwd(); err == nil {
			workDir = cwd
		} else {
			workDir = "."
		}
	}
	if sub := strings.TrimSpace(cfg.Cwd); sub != "" {
		joined := filepath.Join(workDir, sub)
		if info, err := os.Stat(joined); err != nil || !info.IsDir() {
			res.Err = fmt.Sprintf("verify.json 的 cwd 不是有效目录: %s", joined)
			return res
		}
		workDir = joined
	}

	var cmdArgs []string
	if strings.TrimSpace(cfg.Args) != "" {
		var err error
		cmdArgs, err = splitVerifyArgs(cfg.Args)
		if err != nil {
			res.Err = fmt.Sprintf("verify.json 的 args 解析失败: %v", err)
			return res
		}
	}

	if ctx == nil {
		ctx = context.Background()
	}
	if d := cfg.timeout(); d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}

	start := time.Now()
	cmd := exec.CommandContext(ctx, cfg.Command, cmdArgs...)
	cmd.Dir = workDir
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	res.DurationMs = time.Since(start).Milliseconds()
	res.Output = observability.TruncLong(strings.TrimSpace(string(out)), maxVerifyOutputBytes)

	if ctx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
		res.Err = "验证命令超时"
		return res
	}
	if err != nil {
		var exitErr *exec.ExitError
		if ok := asExitError(err, &exitErr); ok {
			res.ExitCode = exitErr.ExitCode()
			res.Err = fmt.Sprintf("验证命令退出码 %d", res.ExitCode)
		} else if isNotFound(err) {
			res.Err = fmt.Sprintf("验证命令不可执行: %v", err)
		} else {
			res.Err = err.Error()
		}
		return res
	}
	res.OK = true
	res.ExitCode = 0
	return res
}

func asExitError(err error, target **exec.ExitError) bool {
	if e, ok := err.(*exec.ExitError); ok {
		*target = e
		return true
	}
	return false
}

func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := err.(*exec.Error); ok {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "executable file not found") ||
		strings.Contains(strings.ToLower(err.Error()), "cannot find the file") // Windows
}

// splitVerifyArgs 按引号规则拆分参数字符串（与 run_command 保持一致：支持单双引号与反斜杠转义）。
func splitVerifyArgs(s string) ([]string, error) {
	var out []string
	var cur strings.Builder
	var quote rune
	escaped := false
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, r := range s {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			continue
		}
		switch {
		case r == '\\':
			escaped = true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote = r
		case r == ' ' || r == '\t':
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("引号未闭合")
	}
	if escaped {
		cur.WriteRune('\\')
	}
	flush()
	return out, nil
}

// describeVerifier 返回给日志/审计用的简短描述。
func DescribeVerifier(v Verifier) string {
	if v == nil {
		return "none"
	}
	if cv, ok := v.(*CommandVerifier); ok {
		parts := []string{strings.TrimSpace(cv.Config.Command)}
		if a := strings.TrimSpace(cv.Config.Args); a != "" {
			parts = append(parts, a)
		}
		if runtime.GOOS == "windows" {
			parts[0] = strings.TrimSuffix(parts[0], ".exe") + "(win)"
		}
		return strings.Join(parts, " ")
	}
	return fmt.Sprintf("%T", v)
}
