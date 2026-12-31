package localtools

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/flint-way/core/tool"
	"os"
	"strings"
)

// MultiEdit 跨多个文件执行原子批量字符串替换：全部校验通过才统一写入磁盘。
type MultiEdit struct {
	*FileSandbox
}

type MultiEditFileItem struct {
	Path  string   `json:"path"`
	Edits []EditOp `json:"edits"`
}

type MultiEditArgs struct {
	Files []MultiEditFileItem `json:"files"`
}

func (m *MultiEdit) Execute(ctx context.Context, argument string) (string, error) {
	var args MultiEditArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if len(args.Files) == 0 {
		return "", fmt.Errorf("files 不能为空")
	}

	type preparedFile struct {
		displayPath string
		absPath     string
		mode        os.FileMode
		newText     string
		diff        string
		replaced    int
	}

	prepared := make([]preparedFile, 0, len(args.Files))
	seen := make(map[string]bool, len(args.Files))

	// 第一阶段：全部校验与内存替换，任一失败绝不落盘
	for idx, f := range args.Files {
		if strings.TrimSpace(f.Path) == "" {
			return "", fmt.Errorf("第 %d 个文件的 path 不能为空", idx+1)
		}
		if len(f.Edits) == 0 {
			return "", fmt.Errorf("文件 %s 的 edits 不能为空", f.Path)
		}
		absPath, err := m.validateWritePath(f.Path)
		if err != nil {
			return "", fmt.Errorf("文件 %s 校验失败: %w", f.Path, err)
		}
		if seen[absPath] {
			return "", fmt.Errorf("files 中包含重复路径 %s，请合并到同一个条目的 edits 数组中", f.Path)
		}
		seen[absPath] = true

		info, err := os.Stat(absPath)
		if err != nil {
			return "", fmt.Errorf("文件 %s 不存在: %w", f.Path, err)
		}
		if info.IsDir() {
			return "", fmt.Errorf("路径 %s 是目录，无法编辑", f.Path)
		}
		if info.Size() > maxFileSize {
			return "", fmt.Errorf("文件 %s 过大 (%d bytes)，最大允许 %d bytes", f.Path, info.Size(), maxFileSize)
		}

		raw, err := os.ReadFile(absPath)
		if err != nil {
			return "", fmt.Errorf("读取文件 %s 失败: %w", f.Path, err)
		}
		origText := string(raw)
		curText, count, err := applyEditOps(origText, f.Edits)
		if err != nil {
			return "", fmt.Errorf("文件 %s: %w", f.Path, err)
		}

		prepared = append(prepared, preparedFile{
			displayPath: f.Path,
			absPath:     absPath,
			mode:        info.Mode(),
			newText:     curText,
			diff:        buildUnifiedDiff(f.Path, origText, curText),
			replaced:    count,
		})
	}

	// 第二阶段：统一写入磁盘
	var sb strings.Builder
	totalEdits := 0
	for _, p := range prepared {
		m.History.RecordBeforeWrite(p.absPath)
		if err := os.WriteFile(p.absPath, []byte(p.newText), p.mode.Perm()); err != nil {
			return "", fmt.Errorf("写入文件 %s 失败: %w", p.displayPath, err)
		}
		totalEdits += p.replaced
		fmt.Fprintf(&sb, "文件 %s（%d 处替换）:\n%s\n", p.displayPath, p.replaced, p.diff)
	}

	return fmt.Sprintf("跨文件原子编辑成功（共 %d 个文件，%d 处替换）：\n\n%s", len(prepared), totalEdits, strings.TrimSpace(sb.String())), nil
}

func (m *MultiEdit) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{Category: tool.CategoryWrite, SideEffect: true, MutatesFS: true}
}

func (m *MultiEdit) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "multi_edit",
		Description: "跨多个文件执行原子批量字符串替换：所有文件的 edits 均校验通过后才统一落盘，任一失败则全部不修改，返回各文件 Unified Diff。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"files": map[string]any{
					"type":        "array",
					"description": "要编辑的文件列表",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"path": map[string]any{"type": "string", "description": "文件路径，相对于工作目录"},
							"edits": map[string]any{
								"type": "array",
								"items": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"old_str":     map[string]any{"type": "string"},
										"new_str":     map[string]any{"type": "string"},
										"replace_all": map[string]any{"type": "boolean"},
									},
									"required": []string{"old_str", "new_str"},
								},
							},
						},
						"required": []string{"path", "edits"},
					},
				},
			},
			"required": []string{"files"},
		},
	}
}
