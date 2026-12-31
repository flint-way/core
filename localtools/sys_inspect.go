package localtools

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/flint-way/core/platform"
	"github.com/flint-way/core/tool"
	"os"
	"os/user"
	"runtime"
	"sort"
	"strings"
	"time"
)

// SysInspect 提供本机系统状态、监听端口、进程列表与脱敏环境变量巡检（Host Profile 专用，只读免审批）。
type SysInspect struct {
	WorkDir string
}

type SysInspectArgs struct {
	Action string `json:"action"` // overview | ports | processes | env
	Filter string `json:"filter,omitempty"`
}

func (s *SysInspect) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{Category: tool.CategoryRead, ReadOnly: true}
}

func (s *SysInspect) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "sys_inspect",
		Description: "本机系统巡检（仅 CLI/桌面端可用，只读免审批）。仅当用户明确询问操作系统/主机/端口/进程/环境变量时才调用，问候闲聊和一般问题不要调用，同一参数不要重复调用。支持 action='overview'（系统/CPU/用户/目录）、'ports'（监听端口）、'processes'（进程列表）、'env'（脱敏环境变量）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type": "string",
					"enum": []string{"overview", "ports", "processes", "env"},
				},
				"filter": map[string]any{
					"type":        "string",
					"description": "可选过滤关键词（如端口号、进程名或环境变量前缀）",
				},
			},
			"required": []string{"action"},
		},
	}
}

func (s *SysInspect) Execute(ctx context.Context, argument string) (string, error) {
	var args SysInspectArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	filter := strings.ToLower(strings.TrimSpace(args.Filter))

	switch args.Action {
	case "overview":
		host, _ := os.Hostname()
		home, _ := os.UserHomeDir()
		wd := s.WorkDir
		if wd == "" {
			wd, _ = os.Getwd()
		}
		uname := ""
		if u, err := user.Current(); err == nil {
			uname = u.Username
		}
		return fmt.Sprintf("操作系统: %s/%s\nCPU 核心: %d\n主机名: %s\n当前用户: %s\n用户主目录: %s\n当前工作区: %s",
			runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), host, uname, home, wd), nil

	case "env":
		return formatMaskedEnv(os.Environ(), filter), nil

	case "ports":
		runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return platform.ListPorts(runCtx, filter, 120)

	case "processes":
		runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return platform.ListProcesses(runCtx, filter, 120)

	default:
		return "", fmt.Errorf("不支持的 action: %s", args.Action)
	}
}

func formatMaskedEnv(environ []string, filter string) string {
	sorted := append([]string(nil), environ...)
	sort.Strings(sorted)
	var out []string
	for _, kv := range sorted {
		idx := strings.IndexByte(kv, '=')
		if idx <= 0 {
			continue
		}
		k := kv[:idx]
		v := kv[idx+1:]
		if filter != "" && !strings.Contains(strings.ToLower(k), filter) {
			continue
		}
		upperK := strings.ToUpper(k)
		if strings.Contains(upperK, "KEY") || strings.Contains(upperK, "SECRET") ||
			strings.Contains(upperK, "TOKEN") || strings.Contains(upperK, "PASS") ||
			strings.Contains(upperK, "CREDENTIAL") || strings.Contains(upperK, "AUTH") {
			v = "***MASKED***"
		}
		out = append(out, k+"="+v)
		if len(out) >= 120 {
			out = append(out, "... [环境变量过多已截断]")
			break
		}
	}
	if len(out) == 0 {
		return "无匹配环境变量"
	}
	return strings.Join(out, "\n")
}
