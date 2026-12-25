package tool

import "context"

// ToolCategory 定义工具的通用能力分类。
type ToolCategory string

const (
	CategoryRead    ToolCategory = "read"
	CategoryWrite   ToolCategory = "write"
	CategoryExec    ToolCategory = "exec"
	CategoryNetwork ToolCategory = "network"
	CategorySystem  ToolCategory = "system"
	CategoryControl ToolCategory = "control"
)

// ToolMetadata 描述工具的副作用、只读性与默认风险等级元数据。
type ToolMetadata struct {
	Category    ToolCategory `json:"category"`
	ReadOnly    bool         `json:"read_only"`
	SideEffect  bool         `json:"side_effect"`
	MutatesFS   bool         `json:"mutates_fs"`
	DefaultTier string       `json:"default_tier,omitempty"`
}

// ToolDefinition 工具元数据定义
type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// Tool 工具接口
type Tool interface {
	Definition() ToolDefinition
	Execute(ctx context.Context, argument string) (string, error)
}

// MetadataProvider 是可选接口，供工具自描述其副作用与只读属性。
type MetadataProvider interface {
	Metadata() ToolMetadata
}

// GetMetadata 提取工具声明的元数据；未实现 MetadataProvider 时返回零值和 false。
func GetMetadata(t Tool) (ToolMetadata, bool) {
	if t == nil {
		return ToolMetadata{}, false
	}
	if p, ok := t.(MetadataProvider); ok {
		return p.Metadata(), true
	}
	return ToolMetadata{}, false
}
