package localtools

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/flint-way/core/tool"
	"os"
	"path/filepath"
	"strings"
)

// MoveFile 移动或重命名工作区内的文件或目录。
type MoveFile struct {
	*FileSandbox
}

type MoveFileArgs struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Overwrite   bool   `json:"overwrite,omitempty"`
}

func (m *MoveFile) Execute(ctx context.Context, argument string) (string, error) {
	var args MoveFileArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if strings.TrimSpace(args.Source) == "" || strings.TrimSpace(args.Destination) == "" {
		return "", fmt.Errorf("source 和 destination 不能为空")
	}

	src, err := m.validateWritePath(args.Source)
	if err != nil {
		return "", err
	}
	dst, err := m.validateWritePath(args.Destination)
	if err != nil {
		return "", err
	}
	if src == dst {
		return fmt.Sprintf("源路径与目标路径相同，无需移动: %s", args.Source), nil
	}

	srcInfo, err := os.Stat(src)
	if err != nil {
		return "", fmt.Errorf("源路径不存在: %w", err)
	}
	if dstInfo, err := os.Stat(dst); err == nil {
		if !args.Overwrite {
			return "", fmt.Errorf("目标路径已存在: %s（如需覆盖请设置 overwrite=true）", args.Destination)
		}
		if dstInfo.IsDir() != srcInfo.IsDir() {
			return "", fmt.Errorf("目标路径类型与源路径不一致，无法覆盖")
		}
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("检查目标路径失败: %w", err)
	}

	if srcInfo.IsDir() {
		srcPrefix := strings.TrimRight(src, string(os.PathSeparator)) + string(os.PathSeparator)
		if strings.HasPrefix(dst, srcPrefix) {
			return "", fmt.Errorf("不能将目录移动到自身子目录内")
		}
	}

	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", fmt.Errorf("创建目标父目录失败: %w", err)
	}

	if !srcInfo.IsDir() {
		m.History.RecordBeforeWrite(src)
		m.History.RecordBeforeWrite(dst)
	}

	if err := os.Rename(src, dst); err != nil {
		// 跨卷或覆盖非空目录时尝试复制+删除回退
		if srcInfo.IsDir() {
			if cpErr := copyDirRecursive(src, dst, args.Overwrite, m.History); cpErr != nil {
				return "", fmt.Errorf("移动目录失败: %w", cpErr)
			}
			if rmErr := os.RemoveAll(src); rmErr != nil {
				return "", fmt.Errorf("目录已复制到目标，但清理源目录失败: %w", rmErr)
			}
		} else {
			if cpErr := copySingleFile(src, dst, srcInfo.Mode()); cpErr != nil {
				return "", fmt.Errorf("移动文件失败: %w", cpErr)
			}
			if rmErr := os.Remove(src); rmErr != nil {
				return "", fmt.Errorf("文件已复制到目标，但删除源文件失败: %w", rmErr)
			}
		}
	}

	return fmt.Sprintf("移动成功: %s -> %s", args.Source, args.Destination), nil
}

func (m *MoveFile) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{Category: tool.CategoryWrite, SideEffect: true, MutatesFS: true}
}

func (m *MoveFile) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "move_file",
		Description: "在工作区内移动或重命名文件与目录。默认禁止覆盖已存在目标，支持 overwrite=true。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"source": map[string]any{
					"type":        "string",
					"description": "源路径，相对于工作目录",
				},
				"destination": map[string]any{
					"type":        "string",
					"description": "目标路径，相对于工作目录",
				},
				"overwrite": map[string]any{
					"type":        "boolean",
					"description": "目标已存在时是否覆盖，默认 false",
				},
			},
			"required": []string{"source", "destination"},
		},
	}
}
