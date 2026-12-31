//go:build eino

// 本文件是 eino 可选适配层（build tag `eino`，默认不编译）：
// eino 类型只出现在本层导出签名中，core 主干（Tool 接口、Agent 循环、
// provider、mcp）零 eino 渗透。默认构建不链接 eino 及其传递依赖
// （sonic/gonja/jsonschema 等），wasm 与原生二进制均受益；需要
// Eino 编排互操作时以 -tags eino 构建，签名与行为不变。

package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
)

// EinoMetadataExtraKey 是 ToolMetadata 在 schema.ToolInfo.Extra 中的存放键。
// schema.ToolInfo 没有与 ToolMetadata 对应的字段，故经 Extra 透传；
// 经 JSON 往返后 Extra 中的值会变成 map[string]any，
// EinoToolInfoToDefinition 对两种形态都能解析。
const EinoMetadataExtraKey = "flintway.tool_metadata"

// DefinitionToEinoToolInfo 将 core ToolDefinition 转为 eino schema.ToolInfo。
// Parameters（JSON Schema map）经 eino-contrib/jsonschema.Schema 转换后
// 以 ParamsOneOf 的 JSON Schema 形态存放；Parameters 为 nil 时 ParamsOneOf
// 为 nil（eino 约定表示无入参），为空 map 时存放空 Schema。
// metadata 非 nil 时写入 Extra[EinoMetadataExtraKey]（含零值，以区分
// “未声明元数据”与“声明了零值元数据”）。
//
// 注意：jsonschema.Schema 不认识的 JSON Schema 扩展字段（如自定义 x-* 键）
// 在转换中会被丢弃。
func DefinitionToEinoToolInfo(def ToolDefinition, metadata *ToolMetadata) (*schema.ToolInfo, error) {
	info := &schema.ToolInfo{
		Name: def.Name,
		Desc: def.Description,
	}
	if def.Parameters != nil {
		raw, err := json.Marshal(def.Parameters)
		if err != nil {
			return nil, fmt.Errorf("tool: marshal parameters of %q: %w", def.Name, err)
		}
		js := &jsonschema.Schema{}
		if err := json.Unmarshal(raw, js); err != nil {
			return nil, fmt.Errorf("tool: parameters of %q is not a valid JSON schema: %w", def.Name, err)
		}
		info.ParamsOneOf = schema.NewParamsOneOfByJSONSchema(js)
	}
	if metadata != nil {
		info.Extra = map[string]any{EinoMetadataExtraKey: *metadata}
	}
	return info, nil
}

// EinoToolInfoToDefinition 将 eino schema.ToolInfo 转回 core ToolDefinition，
// 并从 Extra 中还原 ToolMetadata（不存在时返回 nil）。
// ParamsOneOf 的两种形态（ParameterInfo map 与 JSON Schema）都经
// ToJSONSchema 统一转为 Parameters map；ParamsOneOf 为 nil 时 Parameters
// 为 nil。Extra 中除元数据外的键在 ToolDefinition 中无对应字段，会被丢弃
// （经 FromEinoTool 包装时原始 eino 工具会被保留，见 ToEinoTool）。
func EinoToolInfoToDefinition(info *schema.ToolInfo) (ToolDefinition, *ToolMetadata, error) {
	if info == nil {
		return ToolDefinition{}, nil, fmt.Errorf("tool: nil eino ToolInfo")
	}
	def := ToolDefinition{
		Name:        info.Name,
		Description: info.Desc,
	}
	if info.ParamsOneOf != nil {
		js, err := info.ParamsOneOf.ToJSONSchema()
		if err != nil {
			return ToolDefinition{}, nil, fmt.Errorf("tool: convert parameters of %q: %w", info.Name, err)
		}
		if js != nil {
			raw, err := json.Marshal(js)
			if err != nil {
				return ToolDefinition{}, nil, fmt.Errorf("tool: marshal parameters of %q: %w", info.Name, err)
			}
			// 空 Schema 按 JSON Schema 布尔形态 marshal 为 true，
			// 与 {} 等价；false（拒绝一切）在 map 形态无对应表示。
			switch string(raw) {
			case "true":
				def.Parameters = map[string]any{}
			case "false":
				return ToolDefinition{}, nil, fmt.Errorf("tool: parameters of %q is boolean false schema, not representable as map", info.Name)
			default:
				params := map[string]any{}
				if err := json.Unmarshal(raw, &params); err != nil {
					return ToolDefinition{}, nil, fmt.Errorf("tool: unmarshal parameters of %q: %w", info.Name, err)
				}
				def.Parameters = params
			}
		}
	}
	metadata, err := metadataFromExtra(info.Extra)
	if err != nil {
		return ToolDefinition{}, nil, err
	}
	return def, metadata, nil
}

func metadataFromExtra(extra map[string]any) (*ToolMetadata, error) {
	v, ok := extra[EinoMetadataExtraKey]
	if !ok || v == nil {
		return nil, nil
	}
	switch m := v.(type) {
	case ToolMetadata:
		return &m, nil
	case *ToolMetadata:
		if m == nil {
			return nil, nil
		}
		cp := *m
		return &cp, nil
	default:
		// JSON 往返后为 map[string]any 等形态，经 JSON 再解析。
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("tool: marshal %s from ToolInfo.Extra: %w", EinoMetadataExtraKey, err)
		}
		var parsed ToolMetadata
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, fmt.Errorf("tool: parse %s from ToolInfo.Extra: %w", EinoMetadataExtraKey, err)
		}
		return &parsed, nil
	}
}

// einoToolAdapter 将 core Tool 适配为 eino InvokableTool（同时满足 BaseTool）。
type einoToolAdapter struct {
	core Tool
}

// ToEinoTool 将 core Tool 适配为 eino InvokableTool。
// 工具实现了 MetadataProvider 时，元数据经 ToolInfo.Extra 透传
// （见 EinoMetadataExtraKey）。InvokableRun 直接转发 Execute；
// eino 的 tool.Option（实现专属选项）在 core 侧无对应概念，会被忽略。
// 若 t 本就是 FromEinoTool 的包装结果，则直接返回原始 eino 工具，
// 避免往返转换丢失 Extra 等信息（原始工具须可调用，否则重新包装）。
func ToEinoTool(t Tool) (einotool.InvokableTool, error) {
	if t == nil {
		return nil, fmt.Errorf("tool: nil core tool")
	}
	if w, ok := unwrapEinoWrapper(t); ok {
		if inv, ok := w.eino.(einotool.InvokableTool); ok {
			return inv, nil
		}
	}
	return &einoToolAdapter{core: t}, nil
}

// ToEinoTools 批量适配，任一失败即返回错误。
func ToEinoTools(tools []Tool) ([]einotool.InvokableTool, error) {
	out := make([]einotool.InvokableTool, 0, len(tools))
	for _, t := range tools {
		et, err := ToEinoTool(t)
		if err != nil {
			return nil, err
		}
		out = append(out, et)
	}
	return out, nil
}

func (a *einoToolAdapter) Info(_ context.Context) (*schema.ToolInfo, error) {
	var metadata *ToolMetadata
	if m, ok := GetMetadata(a.core); ok {
		metadata = &m
	}
	return DefinitionToEinoToolInfo(a.core.Definition(), metadata)
}

func (a *einoToolAdapter) InvokableRun(ctx context.Context, argumentsInJSON string, _ ...einotool.Option) (string, error) {
	return a.core.Execute(ctx, argumentsInJSON)
}

// einoWrapper 将 eino BaseTool 适配为 core Tool。
// Definition/Metadata 是构造时 Info(ctx) 的快照，之后 eino 工具的
// Info 变化不会反映到本包装器。
type einoWrapper struct {
	eino       einotool.BaseTool
	definition ToolDefinition
}

// einoWrapperWithMetadata 与 einoWrapper 的区别仅在于实现了
// MetadataProvider，从而 GetMetadata 能区分“未声明”与“零值”。
type einoWrapperWithMetadata struct {
	einoWrapper
	metadata ToolMetadata
}

func (w *einoWrapperWithMetadata) Metadata() ToolMetadata { return w.metadata }

func unwrapEinoWrapper(t Tool) (*einoWrapper, bool) {
	switch w := t.(type) {
	case *einoWrapper:
		return w, true
	case *einoWrapperWithMetadata:
		return &w.einoWrapper, true
	default:
		return nil, false
	}
}

// FromEinoTool 将 eino BaseTool 适配为 core Tool。构造时以 ctx 调用一次
// Info 并缓存 Definition 与元数据（core Definition 无 ctx/错误返回值）。
// Execute 的转发优先级：InvokableTool 直接调用；仅 StreamableTool 时
// 读完流并拼接分片；仅 EnhancedInvokableTool 时以 ToolArgument 调用并
// 拼接文本分片；三者皆无（纯 BaseTool）时 Execute 返回错误。
// 若 t 本就是 ToEinoTool 的适配结果，则直接返回原始 core 工具。
func FromEinoTool(ctx context.Context, t einotool.BaseTool) (Tool, error) {
	if t == nil {
		return nil, fmt.Errorf("tool: nil eino tool")
	}
	if a, ok := t.(*einoToolAdapter); ok {
		return a.core, nil
	}
	info, err := t.Info(ctx)
	if err != nil {
		return nil, fmt.Errorf("tool: eino tool Info: %w", err)
	}
	def, metadata, err := EinoToolInfoToDefinition(info)
	if err != nil {
		return nil, err
	}
	w := einoWrapper{eino: t, definition: def}
	if metadata != nil {
		return &einoWrapperWithMetadata{einoWrapper: w, metadata: *metadata}, nil
	}
	return &w, nil
}

// FromEinoTools 批量适配，任一失败即返回错误。
func FromEinoTools(ctx context.Context, tools []einotool.BaseTool) ([]Tool, error) {
	out := make([]Tool, 0, len(tools))
	for _, t := range tools {
		ct, err := FromEinoTool(ctx, t)
		if err != nil {
			return nil, err
		}
		out = append(out, ct)
	}
	return out, nil
}

func (w *einoWrapper) Definition() ToolDefinition { return w.definition }

func (w *einoWrapper) Execute(ctx context.Context, argument string) (string, error) {
	switch t := w.eino.(type) {
	case einotool.InvokableTool:
		return t.InvokableRun(ctx, argument)
	case einotool.StreamableTool:
		reader, err := t.StreamableRun(ctx, argument)
		if err != nil {
			return "", err
		}
		defer reader.Close()
		var sb strings.Builder
		for {
			chunk, err := reader.Recv()
			if errors.Is(err, io.EOF) {
				return sb.String(), nil
			}
			if err != nil {
				return "", err
			}
			sb.WriteString(chunk)
		}
	case einotool.EnhancedInvokableTool:
		result, err := t.InvokableRun(ctx, &schema.ToolArgument{Text: argument})
		if err != nil {
			return "", err
		}
		if result == nil {
			return "", nil
		}
		var parts []string
		for _, p := range result.Parts {
			if p.Type == schema.ToolPartTypeText {
				parts = append(parts, p.Text)
			}
		}
		return strings.Join(parts, "\n"), nil
	default:
		return "", fmt.Errorf("tool: eino tool %q is not invokable (BaseTool only)", w.definition.Name)
	}
}

var (
	_ einotool.InvokableTool = (*einoToolAdapter)(nil)
	_ Tool                   = (*einoWrapper)(nil)
	_ Tool                   = (*einoWrapperWithMetadata)(nil)
	_ MetadataProvider       = (*einoWrapperWithMetadata)(nil)
)
