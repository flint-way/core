package builtin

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

	path, err := w.validatePath(args.Path)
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

	path, err := d.validatePath(args.Path)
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

	path, err := m.validatePath(args.Path)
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

	src, err := m.validatePath(args.Source)
	if err != nil {
		return "", err
	}
	dst, err := m.validatePath(args.Destination)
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
	dst, err := c.validatePath(args.Destination)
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
