package localtools

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/flint-way/core/tool"
	"os"
	"strings"
)

// ReadFile 读取文件内容（支持按行号范围或字节分段读取）
type ReadFile struct {
	*FileSandbox
}

type ReadFileArgs struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
	Offset    int64  `json:"offset,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

func (r *ReadFile) Execute(ctx context.Context, argument string) (string, error) {
	var args ReadFileArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if args.Path == "" {
		return "", fmt.Errorf("path 不能为空")
	}

	path, err := r.validatePath(args.Path)
	if err != nil {
		return "", err
	}

	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("文件不存在: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("路径是目录，请使用 list_dir")
	}

	totalSize := info.Size()

	// 如果显式传了字节偏移或 limit，走兼容字节分段模式
	if args.Offset > 0 || args.Limit > 0 {
		limit := args.Limit
		if limit == 0 {
			limit = int(totalSize)
		}
		if int64(limit) > maxFileSize {
			limit = maxFileSize
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("读取文件失败: %w", err)
		}
		start := args.Offset
		if start < 0 {
			start = 0
		}
		if start > totalSize {
			start = totalSize
		}
		end := start + int64(limit)
		if end > totalSize {
			end = totalSize
		}
		segment := content[start:end]
		truncated := ""
		if end < totalSize {
			truncated = fmt.Sprintf("\n... [文件共 %d 字节，已读 %d-%d，余下未读，如需继续请指定 offset=%d]", totalSize, start+1, end, end)
		}
		return fmt.Sprintf("文件 %s 的内容（共 %d 字节，已读 %d 字节）%s:\n\n%s", args.Path, totalSize, len(segment), truncated, string(segment)), nil
	}

	if totalSize > 2*1024*1024 {
		return "", fmt.Errorf("文件过大 (%d bytes)，超过 2MB，请使用 offset/limit 分段读取", totalSize)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("读取文件失败: %w", err)
	}
	norm := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines := strings.Split(norm, "\n")
	totalLines := len(lines)

	startLine := args.StartLine
	if startLine <= 0 {
		startLine = 1
	}
	endLine := args.EndLine
	if endLine <= 0 {
		endLine = startLine + 299
	}
	if endLine-startLine > 499 {
		endLine = startLine + 499
	}
	if startLine > totalLines {
		return fmt.Sprintf("文件 %s 共 %d 行，请求的起始行 %d 超出范围。", args.Path, totalLines, startLine), nil
	}
	if endLine > totalLines {
		endLine = totalLines
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "文件 %s（第 %d-%d 行，共 %d 行）：\n", args.Path, startLine, endLine, totalLines)
	for i := startLine; i <= endLine; i++ {
		fmt.Fprintf(&sb, "%4d | %s\n", i, lines[i-1])
	}
	if endLine < totalLines {
		fmt.Fprintf(&sb, "... [余下 %d 行未显示，继续请指定 start_line=%d]", totalLines-endLine, endLine+1)
	}
	return sb.String(), nil
}

func (r *ReadFile) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{Category: tool.CategoryRead, ReadOnly: true}
}

func (r *ReadFile) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "read_file",
		Description: "读取工作区内指定文件内容并附带行号。支持 start_line/end_line 按行号精确读取（默认 1-300 行），也支持 offset/limit 字节分段。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "文件路径，相对于工作目录，如 'main.go' 或 'agent/agent.go'",
				},
				"start_line": map[string]any{
					"type":        "integer",
					"description": "起始行号（1-based），默认 1",
				},
				"end_line": map[string]any{
					"type":        "integer",
					"description": "结束行号（1-based，包含），默认 start_line + 299",
				},
				"offset": map[string]any{
					"type":        "integer",
					"description": "可选：起始字节偏移（兼容大文件字节分段）",
				},
				"limit": map[string]any{
					"type":        "integer",
					"description": "可选：最多读取字节数",
				},
			},
			"required": []string{"path"},
		},
	}
}
