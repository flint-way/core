package localtools

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/flint-way/core/tool"
	"os"
)

// Mkdir 创建目录
type Mkdir struct {
	*FileSandbox
}

type MkdirArgs struct {
	Path      string `json:"path"`
	Recursive bool   `json:"recursive,omitempty"`
}

func (m *Mkdir) Execute(ctx context.Context, argument string) (string, error) {
	var args MkdirArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if args.Path == "" {
		return "", fmt.Errorf("path 不能为空")
	}

	path, err := m.validateWritePath(args.Path)
	if err != nil {
		return "", err
	}

	if args.Recursive {
		if err := os.MkdirAll(path, 0o755); err != nil {
			return "", fmt.Errorf("创建目录失败: %w", err)
		}
	} else {
		if err := os.Mkdir(path, 0o755); err != nil {
			return "", fmt.Errorf("创建目录失败: %w", err)
		}
	}

	return fmt.Sprintf("创建目录 %s 成功", args.Path), nil
}

func (m *Mkdir) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{Category: tool.CategoryWrite, SideEffect: true, MutatesFS: true}
}

func (m *Mkdir) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "mkdir",
		Description: "在工作区内创建目录（支持递归创建）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "要创建的目录路径，相对于工作目录",
				},
				"recursive": map[string]any{
					"type":        "boolean",
					"description": "是否递归创建父目录，默认 false",
				},
			},
			"required": []string{"path"},
		},
	}
}
