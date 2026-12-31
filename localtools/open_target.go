package localtools

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/flint-way/core/platform"
	"github.com/flint-way/core/tool"
	"strings"
	"time"
)

// OpenTarget 用系统默认应用打开文件、目录或 URL（高风险需审批，Host Profile 专用）。
type OpenTarget struct{}

type OpenTargetArgs struct {
	Target string `json:"target"`
}

func (o *OpenTarget) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{Category: tool.CategorySystem, SideEffect: true}
}

func (o *OpenTarget) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "open_target",
		Description: "用系统默认应用程序打开本机文件、目录或浏览器 URL（仅 CLI/桌面端可用）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"target": map[string]any{
					"type":        "string",
					"description": "文件路径、目录路径或 https:// URL",
				},
			},
			"required": []string{"target"},
		},
	}
}

func (o *OpenTarget) Execute(ctx context.Context, argument string) (string, error) {
	var args OpenTargetArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	target := strings.TrimSpace(args.Target)
	if target == "" {
		return "", fmt.Errorf("target 不能为空")
	}
	if !strings.HasPrefix(strings.ToLower(target), "http://") && !strings.HasPrefix(strings.ToLower(target), "https://") {
		target = platform.ExpandHome(target)
	}

	runCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if err := platform.OpenTarget(runCtx, target); err != nil {
		return "", err
	}
	return fmt.Sprintf("已调用系统默认程序打开: %s", target), nil
}
