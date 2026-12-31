package localtools

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/flint-way/core/tool"
	"os"
)

// DeleteFile 删除文件
type DeleteFile struct {
	*FileSandbox
}

type DeleteFileArgs struct {
	Path string `json:"path"`
}

func (d *DeleteFile) Execute(ctx context.Context, argument string) (string, error) {
	var args DeleteFileArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if args.Path == "" {
		return "", fmt.Errorf("path 不能为空")
	}

	path, err := d.validateWritePath(args.Path)
	if err != nil {
		return "", err
	}

	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("路径不存在: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("路径是目录，请使用 rm_dir 或先清空目录")
	}

	d.History.RecordBeforeWrite(path)
	if err := os.Remove(path); err != nil {
		return "", fmt.Errorf("删除文件失败: %w", err)
	}

	return fmt.Sprintf("删除文件 %s 成功", args.Path), nil
}

func (d *DeleteFile) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{Category: tool.CategoryWrite, SideEffect: true, MutatesFS: true}
}

func (d *DeleteFile) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "delete_file",
		Description: "在工作区内删除指定文件（不支持删除非空目录）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "要删除的文件路径，相对于工作目录",
				},
			},
			"required": []string{"path"},
		},
	}
}
