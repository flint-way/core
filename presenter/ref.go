package presenter

import "strings"

// RefKind 标识被引用内容的类别。引用制是快照体积可控的前提：
// 快照只存状态枚举 + 引用 ID，不存正文副本。
type RefKind string

const (
	RefMessage    RefKind = "message"     // 用户/助手消息正文
	RefReasoning  RefKind = "reasoning"   // 思考内容
	RefToolArgs   RefKind = "tool_args"   // 工具调用参数
	RefToolResult RefKind = "tool_result" // 工具结果
	RefErrorRaw   RefKind = "error_raw"   // 原始错误细节（折叠展示）
	RefPlan       RefKind = "plan"        // 计划文本
	RefAttachment RefKind = "attachment"  // 附件
	RefFile       RefKind = "file"        // 文件产物
)

// DanglingPlaceholder 是引用悬空（原始内容已被清理删除）时的
// 降级占位文案，三端共用同一口径。
const DanglingPlaceholder = "原始内容已删除"

// Ref 是对一份外部存储内容的引用。Preview 是截断预览（归约时
// 按上限裁剪），只用于列表/卡片速览，不替代正文。
type Ref struct {
	Kind      RefKind `json:"kind"`
	ID        string  `json:"id"`
	Preview   string  `json:"preview,omitempty"`
	SizeBytes int64   `json:"size_bytes,omitempty"`
	// Missing 为真表示引用悬空：原始内容已删除，端侧渲染
	// DanglingPlaceholder 占位，其余语义状态（如步骤状态）保留。
	Missing bool `json:"missing,omitempty"`
}

// IsZero 报告引用是否为空（未设置）。
func (r Ref) IsZero() bool { return r.ID == "" && r.Kind == "" }

// DisplayPreview 返回端侧应展示的预览：悬空时为占位文案。
func (r Ref) DisplayPreview() string {
	if r.Missing {
		return DanglingPlaceholder
	}
	return r.Preview
}

func equalRefs(a, b []Ref) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// capPreview 按 rune 上限裁剪预览，超限加省略号。max<=0 表示
// 不裁剪（仅测试/特殊调用方使用，生产走 Reducer 配置）。
func capPreview(s string, max int) string {
	if max <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return strings.TrimRight(string(r[:max]), " \t\r\n") + "…"
}
