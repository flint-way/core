package localtools

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/flint-way/core/tool"
	"os"
	"path/filepath"
)

// WriteFile 写入文件内容
type WriteFile struct {
	*FileSandbox
}

type WriteFileArgs struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	Append  bool   `json:"append,omitempty"`
}

func (w *WriteFile) Execute(ctx context.Context, argument string) (string, error) {
	var args WriteFileArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if args.Path == "" {
		return "", fmt.Errorf("path 不能为空")
	}

	path, err := w.validateWritePath(args.Path)
	if err != nil {
		return "", err
	}

	// 确保父目录存在
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("创建目录失败: %w", err)
	}

	w.History.RecordBeforeWrite(path)

	flag := os.O_CREATE | os.O_TRUNC | os.O_WRONLY
	if args.Append {
		flag = os.O_CREATE | os.O_APPEND | os.O_WRONLY
	}
	f, err := os.OpenFile(path, flag, 0o644)
	if err != nil {
		return "", fmt.Errorf("打开文件失败: %w", err)
	}
	defer f.Close()

	if _, err := f.WriteString(args.Content); err != nil {
		return "", fmt.Errorf("写入文件失败: %w", err)
	}

	action := "写入"
	if args.Append {
		action = "追加"
	}
	return fmt.Sprintf("%s文件 %s 成功（%d 字节）", action, args.Path, len(args.Content)), nil
}

func (w *WriteFile) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{Category: tool.CategoryWrite, SideEffect: true, MutatesFS: true}
}

func (w *WriteFile) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "write_file",
		Description: "在工作区内创建或覆盖写入文件（支持追加）。自动创建父目录。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "文件路径，相对于工作目录",
				},
				"content": map[string]any{
					"type":        "string",
					"description": "要写入的文件内容",
				},
				"append": map[string]any{
					"type":        "boolean",
					"description": "是否追加到文件末尾而非覆盖，默认 false",
				},
			},
			"required": []string{"path", "content"},
		},
	}
}
