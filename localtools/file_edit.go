package localtools

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/flint-way/core/tool"
	"os"
	"strings"
)

// EditFile 按字符串替换编辑文件
type EditFile struct {
	*FileSandbox
}

// EditOp 描述单次字符串替换操作。
type EditOp struct {
	OldStr     string `json:"old_str"`
	NewStr     string `json:"new_str"`
	ReplaceAll bool   `json:"replace_all,omitempty"`
}

type EditFileArgs struct {
	Path       string   `json:"path"`
	OldStr     string   `json:"old_str,omitempty"`
	NewStr     string   `json:"new_str,omitempty"`
	ReplaceAll bool     `json:"replace_all,omitempty"`
	Edits      []EditOp `json:"edits,omitempty"`
}

func (e *EditFile) Execute(ctx context.Context, argument string) (string, error) {
	var args EditFileArgs
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	if args.Path == "" {
		return "", fmt.Errorf("path 不能为空")
	}

	ops := args.Edits
	if len(ops) == 0 {
		ops = []EditOp{{OldStr: args.OldStr, NewStr: args.NewStr, ReplaceAll: args.ReplaceAll}}
	}
	for i, op := range ops {
		if op.OldStr == "" {
			return "", fmt.Errorf("第 %d 处编辑的 old_str 不能为空", i+1)
		}
	}

	path, err := e.validateWritePath(args.Path)
	if err != nil {
		return "", err
	}

	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("文件不存在: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("路径是目录，无法编辑")
	}
	if info.Size() > maxFileSize {
		return "", fmt.Errorf("文件过大 (%d bytes)，无法编辑，最大允许 %d bytes", info.Size(), maxFileSize)
	}

	content, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("读取文件失败: %w", err)
	}

	origText := string(content)
	curText, totalReplaced, err := applyEditOps(origText, ops)
	if err != nil {
		return "", err
	}

	e.History.RecordBeforeWrite(path)
	if err := os.WriteFile(path, []byte(curText), 0o644); err != nil {
		return "", fmt.Errorf("写入文件失败: %w", err)
	}

	diffText := buildUnifiedDiff(args.Path, origText, curText)
	return fmt.Sprintf("编辑文件 %s 成功（共 %d 处变更）\n```diff\n%s```", args.Path, totalReplaced, diffText), nil
}

// buildUnifiedDiff 生成精简的 Unified Diff 片段（含上下 2 行上下文）。
func buildUnifiedDiff(relPath, before, after string) string {
	oldLines := strings.Split(strings.ReplaceAll(before, "\r\n", "\n"), "\n")
	newLines := strings.Split(strings.ReplaceAll(after, "\r\n", "\n"), "\n")

	prefix := 0
	for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(oldLines)-prefix && suffix < len(newLines)-prefix &&
		oldLines[len(oldLines)-1-suffix] == newLines[len(newLines)-1-suffix] {
		suffix++
	}

	ctxStart := prefix - 2
	if ctxStart < 0 {
		ctxStart = 0
	}
	oldEnd := len(oldLines) - suffix
	newEnd := len(newLines) - suffix
	ctxOldEnd := oldEnd + 2
	if ctxOldEnd > len(oldLines) {
		ctxOldEnd = len(oldLines)
	}
	ctxNewEnd := newEnd + 2
	if ctxNewEnd > len(newLines) {
		ctxNewEnd = len(newLines)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "--- a/%s\n+++ b/%s\n@@ -%d,%d +%d,%d @@\n",
		relPath, relPath, ctxStart+1, ctxOldEnd-ctxStart, ctxStart+1, ctxNewEnd-ctxStart)
	for i := ctxStart; i < prefix; i++ {
		fmt.Fprintf(&sb, " %s\n", oldLines[i])
	}
	for i := prefix; i < oldEnd; i++ {
		fmt.Fprintf(&sb, "-%s\n", oldLines[i])
	}
	for i := prefix; i < newEnd; i++ {
		fmt.Fprintf(&sb, "+%s\n", newLines[i])
	}
	for i := oldEnd; i < ctxOldEnd; i++ {
		fmt.Fprintf(&sb, " %s\n", oldLines[i])
	}
	return sb.String()
}

func (e *EditFile) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{Category: tool.CategoryWrite, SideEffect: true, MutatesFS: true}
}

func (e *EditFile) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "edit_file",
		Description: "在工作区内按字符串替换编辑文件（支持单处 old_str/new_str 或批量原子 edits 数组）。多处匹配且未设 replace_all 时会报错并提示行号，修改后返回 Unified Diff。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "文件路径，相对于工作目录",
				},
				"old_str": map[string]any{
					"type":        "string",
					"description": "单处编辑：要替换的旧字符串（需唯一匹配）",
				},
				"new_str": map[string]any{
					"type":        "string",
					"description": "单处编辑：新字符串",
				},
				"replace_all": map[string]any{
					"type":        "boolean",
					"description": "单处编辑：是否替换全部匹配，默认 false",
				},
				"edits": map[string]any{
					"type":        "array",
					"description": "可选：批量原子编辑列表，全部校验通过后一次性写入",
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
			"required": []string{"path"},
		},
	}
}

// applyEditOps 在内存中依次校验并应用编辑操作，任一失败返回错误且不修改磁盘。
func applyEditOps(origText string, ops []EditOp) (string, int, error) {
	curText := origText
	totalReplaced := 0
	for i, op := range ops {
		if op.OldStr == "" {
			return "", 0, fmt.Errorf("第 %d 处编辑的 old_str 不能为空", i+1)
		}
		count := strings.Count(curText, op.OldStr)
		if count == 0 {
			return "", 0, fmt.Errorf("第 %d 处编辑未找到匹配内容，请先用 read_file 核对精确行内容", i+1)
		}
		if !op.ReplaceAll && count > 1 {
			var lineNums []string
			pos := 0
			for {
				idx := strings.Index(curText[pos:], op.OldStr)
				if idx < 0 {
					break
				}
				lineNo := strings.Count(curText[:pos+idx], "\n") + 1
				lineNums = append(lineNums, fmt.Sprintf("%d", lineNo))
				pos += idx + len(op.OldStr)
			}
			return "", 0, fmt.Errorf("第 %d 处编辑找到 %d 处匹配（行号: %s），请补充更多上下文使 old_str 唯一，或设置 replace_all=true", i+1, count, strings.Join(lineNums, ", "))
		}
		if op.ReplaceAll {
			curText = strings.ReplaceAll(curText, op.OldStr, op.NewStr)
			totalReplaced += count
		} else {
			curText = strings.Replace(curText, op.OldStr, op.NewStr, 1)
			totalReplaced++
		}
	}
	return curText, totalReplaced, nil
}
