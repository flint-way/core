package localtools

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/flint-way/core/tool"
	"os"
	"strings"
)

// ListDir 列出目录内容
type ListDir struct {
	*FileSandbox
}

const listDirPageSize = 200 // list_dir 单页最多条目数，避免大目录撑爆上下文

type ListDirArgs struct {
	Path   string `json:"path"`
	Offset int    `json:"offset,omitempty"` // 跳过前 offset 个条目（按 ReadDir 已排序的顺序）
	Limit  int    `json:"limit,omitempty"`  // 本页最多返回条目数，默认/上限 listDirPageSize
}

func (l *ListDir) Execute(ctx context.Context, argument string) (string, error) {
	var args ListDirArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if args.Path == "" {
		args.Path = "."
	}
	if args.Offset < 0 {
		args.Offset = 0
	}
	if args.Limit <= 0 || args.Limit > listDirPageSize {
		args.Limit = listDirPageSize
	}

	path, err := l.validatePath(args.Path)
	if err != nil {
		return "", err
	}

	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("路径不存在: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("路径不是目录")
	}

	entries, err := os.ReadDir(path)
	if err != nil {
		return "", fmt.Errorf("读取目录失败: %w", err)
	}

	total := len(entries)
	if args.Offset > total {
		args.Offset = total
	}
	end := args.Offset + args.Limit
	if end > total {
		end = total
	}
	page := entries[args.Offset:end]

	var sb strings.Builder
	fmt.Fprintf(&sb, "目录 %s 的内容（共 %d 项，显示第 %d-%d 项）：\n", args.Path, total, args.Offset+1, end)
	for _, e := range page {
		typeIcon := "  "
		if e.IsDir() {
			typeIcon = "[D]"
		}
		size := ""
		if !e.IsDir() {
			if fi, err := e.Info(); err == nil {
				size = fmt.Sprintf(" (%d bytes)", fi.Size())
			}
		}
		fmt.Fprintf(&sb, "%s %s%s\n", typeIcon, e.Name(), size)
	}
	if end < total {
		fmt.Fprintf(&sb, "... [还有 %d 项未显示，继续请指定 offset=%d]\n", total-end, end)
	}
	return sb.String(), nil
}

func (l *ListDir) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{Category: tool.CategoryRead, ReadOnly: true}
}

func (l *ListDir) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "list_dir",
		Description: "列出工作区内指定目录的文件和文件夹。只能访问当前工作目录范围内的路径。大目录自动分页，每页最多 200 项。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "要列出的目录路径，相对于工作目录，如 '.' 或 'src'，默认为 '.'",
				},
				"offset": map[string]any{
					"type":        "integer",
					"description": "跳过前多少个条目，用于翻页，默认 0",
				},
				"limit": map[string]any{
					"type":        "integer",
					"description": "本页最多返回多少项（上限 200）",
				},
			},
		},
	}
}
