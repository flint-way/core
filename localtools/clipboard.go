package localtools

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/flint-way/core/platform"
	"github.com/flint-way/core/tool"
	"time"
)

// Clipboard 读写本机系统剪贴板（Host Profile 专用）。
type Clipboard struct{}

type ClipboardArgs struct {
	Action string `json:"action"` // read | write
	Text   string `json:"text,omitempty"`
}

func (c *Clipboard) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{Category: tool.CategorySystem, SideEffect: true}
}

func (c *Clipboard) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "clipboard",
		Description: "读取或写入本机系统剪贴板（仅 CLI/桌面端可用）。action='read' 读取剪贴板文本，'write' 将 text 写入剪贴板。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type": "string",
					"enum": []string{"read", "write"},
				},
				"text": map[string]any{
					"type":        "string",
					"description": "仅 action='write' 时需要，要写入剪贴板的文本",
				},
			},
			"required": []string{"action"},
		},
	}
}

func (c *Clipboard) Execute(ctx context.Context, argument string) (string, error) {
	var args ClipboardArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	runCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	switch args.Action {
	case "read":
		return platform.ReadClipboard(runCtx)

	case "write":
		if err := platform.WriteClipboard(runCtx, args.Text); err != nil {
			return "", err
		}
		return fmt.Sprintf("已写入剪贴板（%d 字节）", len(args.Text)), nil

	default:
		return "", fmt.Errorf("不支持的 action: %s（可选 read / write）", args.Action)
	}
}
