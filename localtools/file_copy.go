package localtools

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/flint-way/core/tool"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// CopyFile 复制工作区内的文件或目录。
type CopyFile struct {
	*FileSandbox
}

type CopyFileArgs struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Overwrite   bool   `json:"overwrite,omitempty"`
}

func (c *CopyFile) Execute(ctx context.Context, argument string) (string, error) {
	var args CopyFileArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if strings.TrimSpace(args.Source) == "" || strings.TrimSpace(args.Destination) == "" {
		return "", fmt.Errorf("source 和 destination 不能为空")
	}

	src, err := c.validatePath(args.Source)
	if err != nil {
		return "", err
	}
	dst, err := c.validateWritePath(args.Destination)
	if err != nil {
		return "", err
	}
	if src == dst {
		return "", fmt.Errorf("源路径与目标路径不能相同")
	}

	srcInfo, err := os.Stat(src)
	if err != nil {
		return "", fmt.Errorf("源路径不存在: %w", err)
	}

	if srcInfo.IsDir() {
		srcPrefix := strings.TrimRight(src, string(os.PathSeparator)) + string(os.PathSeparator)
		if strings.HasPrefix(dst, srcPrefix) {
			return "", fmt.Errorf("不能将目录复制到自身子目录内")
		}
		if err := copyDirRecursive(src, dst, args.Overwrite, c.History); err != nil {
			return "", fmt.Errorf("复制目录失败: %w", err)
		}
		return fmt.Sprintf("复制目录成功: %s -> %s", args.Source, args.Destination), nil
	}

	if _, err := os.Stat(dst); err == nil && !args.Overwrite {
		return "", fmt.Errorf("目标文件已存在: %s（如需覆盖请设置 overwrite=true）", args.Destination)
	}
	c.History.RecordBeforeWrite(dst)
	if err := copySingleFile(src, dst, srcInfo.Mode()); err != nil {
		return "", fmt.Errorf("复制文件失败: %w", err)
	}
	return fmt.Sprintf("复制文件成功: %s -> %s", args.Source, args.Destination), nil
}

func copySingleFile(src, dst string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode.Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func copyDirRecursive(src, dst string, overwrite bool, history *FileHistory) error {
	if dstInfo, err := os.Stat(dst); err == nil {
		if !dstInfo.IsDir() {
			return fmt.Errorf("目标已存在且不是目录: %s", dst)
		}
		if !overwrite {
			return fmt.Errorf("目标目录已存在: %s（如需合并覆盖请设置 overwrite=true）", dst)
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	return filepath.WalkDir(src, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if _, err := os.Stat(target); err == nil && !overwrite {
			return fmt.Errorf("目标文件已存在: %s", target)
		}
		if history != nil {
			history.RecordBeforeWrite(target)
		}
		return copySingleFile(p, target, info.Mode())
	})
}

func (c *CopyFile) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{Category: tool.CategoryWrite, SideEffect: true, MutatesFS: true}
}

func (c *CopyFile) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "copy_file",
		Description: "在工作区内复制文件或递归复制目录。默认禁止覆盖已存在目标，支持 overwrite=true。",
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
