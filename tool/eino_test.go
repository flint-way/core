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
	"reflect"
	"testing"

	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

type fakeCoreTool struct {
	def      ToolDefinition
	metadata *ToolMetadata
	execute  func(ctx context.Context, argument string) (string, error)
}

func (f *fakeCoreTool) Definition() ToolDefinition { return f.def }
func (f *fakeCoreTool) Execute(ctx context.Context, argument string) (string, error) {
	if f.execute != nil {
		return f.execute(ctx, argument)
	}
	return "ok:" + argument, nil
}

// fakeCoreToolWithMetadata 单独成型，以区分是否实现 MetadataProvider。
type fakeCoreToolWithMetadata struct {
	fakeCoreTool
}

func (f *fakeCoreToolWithMetadata) Metadata() ToolMetadata { return *f.metadata }

func sampleDefinition() ToolDefinition {
	return ToolDefinition{
		Name:        "search",
		Description: "search things",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "q"},
				"limit": map[string]any{"type": "integer", "minimum": float64(1)},
				"mode":  map[string]any{"type": "string", "enum": []any{"fast", "deep"}},
				"tags":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"opts": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"verbose": map[string]any{"type": "boolean"},
					},
					"required":             []any{"verbose"},
					"additionalProperties": false,
				},
			},
			"required": []any{"query"},
		},
	}
}

func sampleMetadata() ToolMetadata {
	return ToolMetadata{
		Category:    CategoryNetwork,
		ReadOnly:    true,
		SideEffect:  false,
		MutatesFS:   false,
		DefaultTier: "L0_READONLY",
	}
}

func TestDefinitionToolInfoRoundTrip(t *testing.T) {
	def := sampleDefinition()
	meta := sampleMetadata()

	info, err := DefinitionToEinoToolInfo(def, &meta)
	if err != nil {
		t.Fatalf("DefinitionToEinoToolInfo: %v", err)
	}
	if info.Name != def.Name || info.Desc != def.Description {
		t.Fatalf("unexpected info: %+v", info)
	}
	if info.ParamsOneOf == nil {
		t.Fatal("ParamsOneOf is nil")
	}

	gotDef, gotMeta, err := EinoToolInfoToDefinition(info)
	if err != nil {
		t.Fatalf("EinoToolInfoToDefinition: %v", err)
	}
	if !reflect.DeepEqual(gotDef, def) {
		t.Fatalf("definition round trip mismatch:\n got %+v\nwant %+v", gotDef, def)
	}
	if gotMeta == nil || *gotMeta != meta {
		t.Fatalf("metadata round trip mismatch: got %+v want %+v", gotMeta, meta)
	}
}

func TestDefinitionToolInfoRoundTripViaJSON(t *testing.T) {
	// ToolInfo 经 JSON 往返后 Extra 里的元数据变成 map[string]any，仍须可解析。
	def := sampleDefinition()
	meta := sampleMetadata()
	info, err := DefinitionToEinoToolInfo(def, &meta)
	if err != nil {
		t.Fatalf("DefinitionToEinoToolInfo: %v", err)
	}
	raw, err := json.Marshal(info)
	if err != nil {
		t.Fatalf("marshal info: %v", err)
	}
	var decoded schema.ToolInfo
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal info: %v", err)
	}
	gotDef, gotMeta, err := EinoToolInfoToDefinition(&decoded)
	if err != nil {
		t.Fatalf("EinoToolInfoToDefinition: %v", err)
	}
	if !reflect.DeepEqual(gotDef, def) {
		t.Fatalf("definition JSON round trip mismatch:\n got %+v\nwant %+v", gotDef, def)
	}
	if gotMeta == nil || *gotMeta != meta {
		t.Fatalf("metadata JSON round trip mismatch: got %+v want %+v", gotMeta, meta)
	}
}

func TestDefinitionToolInfoNilAndEmptyParameters(t *testing.T) {
	info, err := DefinitionToEinoToolInfo(ToolDefinition{Name: "noop"}, nil)
	if err != nil {
		t.Fatalf("DefinitionToEinoToolInfo: %v", err)
	}
	if info.ParamsOneOf != nil {
		t.Fatalf("nil Parameters should give nil ParamsOneOf, got %+v", info.ParamsOneOf)
	}
	if len(info.Extra) != 0 {
		t.Fatalf("nil metadata should give empty Extra, got %+v", info.Extra)
	}
	def, meta, err := EinoToolInfoToDefinition(info)
	if err != nil {
		t.Fatalf("EinoToolInfoToDefinition: %v", err)
	}
	if def.Parameters != nil || meta != nil {
		t.Fatalf("expected nil Parameters/metadata, got %+v / %+v", def, meta)
	}

	info, err = DefinitionToEinoToolInfo(ToolDefinition{Name: "empty", Parameters: map[string]any{}}, nil)
	if err != nil {
		t.Fatalf("DefinitionToEinoToolInfo empty: %v", err)
	}
	def, _, err = EinoToolInfoToDefinition(info)
	if err != nil {
		t.Fatalf("EinoToolInfoToDefinition empty: %v", err)
	}
	if def.Parameters == nil || len(def.Parameters) != 0 {
		t.Fatalf("empty Parameters should round trip to empty map, got %+v", def.Parameters)
	}
}

func TestEinoToolInfoParamsForm(t *testing.T) {
	// ParamsOneOf 的 ParameterInfo 形态也须能转回 Parameters map。
	info := &schema.ToolInfo{
		Name: "add",
		Desc: "add numbers",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			"a": {Type: schema.Integer, Desc: "first", Required: true},
			"b": {Type: schema.Integer, Desc: "second"},
		}),
	}
	def, meta, err := EinoToolInfoToDefinition(info)
	if err != nil {
		t.Fatalf("EinoToolInfoToDefinition: %v", err)
	}
	if meta != nil {
		t.Fatalf("unexpected metadata: %+v", meta)
	}
	props, _ := def.Parameters["properties"].(map[string]any)
	a, _ := props["a"].(map[string]any)
	if def.Parameters["type"] != "object" || a["type"] != "integer" || a["description"] != "first" {
		t.Fatalf("unexpected parameters: %+v", def.Parameters)
	}
	required, _ := def.Parameters["required"].([]any)
	if len(required) != 1 || required[0] != "a" {
		t.Fatalf("unexpected required: %+v", def.Parameters["required"])
	}
}

func TestCoreToEinoToolCallAndMetadata(t *testing.T) {
	meta := sampleMetadata()
	core := &fakeCoreToolWithMetadata{fakeCoreTool: fakeCoreTool{
		def:      sampleDefinition(),
		metadata: &meta,
		execute: func(_ context.Context, argument string) (string, error) {
			return "ran:" + argument, nil
		},
	}}

	et, err := ToEinoTool(core)
	if err != nil {
		t.Fatalf("ToEinoTool: %v", err)
	}
	var _ einotool.BaseTool = et

	info, err := et.Info(context.Background())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	_, gotMeta, err := EinoToolInfoToDefinition(info)
	if err != nil || gotMeta == nil || *gotMeta != meta {
		t.Fatalf("metadata via Info mismatch: %+v err=%v", gotMeta, err)
	}

	out, err := et.InvokableRun(context.Background(), `{"query":"x"}`)
	if err != nil || out != `ran:{"query":"x"}` {
		t.Fatalf("InvokableRun: out=%q err=%v", out, err)
	}

	// 往返：eino 适配结果转回 core 应得到原始工具。
	back, err := FromEinoTool(context.Background(), et)
	if err != nil {
		t.Fatalf("FromEinoTool: %v", err)
	}
	if back != Tool(core) {
		t.Fatalf("round trip should return original core tool, got %T", back)
	}
}

func TestCoreToEinoToolWithoutMetadata(t *testing.T) {
	core := &fakeCoreTool{def: ToolDefinition{Name: "plain"}}
	et, err := ToEinoTool(core)
	if err != nil {
		t.Fatalf("ToEinoTool: %v", err)
	}
	info, err := et.Info(context.Background())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if _, ok := info.Extra[EinoMetadataExtraKey]; ok {
		t.Fatalf("metadata should be absent from Extra: %+v", info.Extra)
	}
}

type fakeEinoTool struct {
	info *schema.ToolInfo
	run  func(ctx context.Context, argumentsInJSON string) (string, error)
}

func (f *fakeEinoTool) Info(_ context.Context) (*schema.ToolInfo, error) { return f.info, nil }
func (f *fakeEinoTool) InvokableRun(ctx context.Context, argumentsInJSON string, _ ...einotool.Option) (string, error) {
	if f.run != nil {
		return f.run(ctx, argumentsInJSON)
	}
	return "eino:" + argumentsInJSON, nil
}

type fakeEinoBaseTool struct{ info *schema.ToolInfo }

func (f *fakeEinoBaseTool) Info(_ context.Context) (*schema.ToolInfo, error) { return f.info, nil }

type fakeEinoStreamableTool struct{ info *schema.ToolInfo }

func (f *fakeEinoStreamableTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return f.info, nil
}
func (f *fakeEinoStreamableTool) StreamableRun(_ context.Context, _ string, _ ...einotool.Option) (*schema.StreamReader[string], error) {
	return schema.StreamReaderFromArray([]string{"a", "b", "c"}), nil
}

func TestEinoToCoreToolCallAndMetadata(t *testing.T) {
	def := sampleDefinition()
	meta := sampleMetadata()
	info, err := DefinitionToEinoToolInfo(def, &meta)
	if err != nil {
		t.Fatalf("DefinitionToEinoToolInfo: %v", err)
	}
	et := &fakeEinoTool{info: info}

	core, err := FromEinoTool(context.Background(), et)
	if err != nil {
		t.Fatalf("FromEinoTool: %v", err)
	}
	if !reflect.DeepEqual(core.Definition(), def) {
		t.Fatalf("definition mismatch:\n got %+v\nwant %+v", core.Definition(), def)
	}
	gotMeta, ok := GetMetadata(core)
	if !ok || gotMeta != meta {
		t.Fatalf("metadata mismatch: %+v ok=%v", gotMeta, ok)
	}
	out, err := core.Execute(context.Background(), `{"query":"y"}`)
	if err != nil || out != `eino:{"query":"y"}` {
		t.Fatalf("Execute: out=%q err=%v", out, err)
	}

	// 往返：core 包装转回 eino 应得到原始 eino 工具（Extra 不丢失）。
	back, err := ToEinoTool(core)
	if err != nil {
		t.Fatalf("ToEinoTool: %v", err)
	}
	if back != einotool.InvokableTool(et) {
		t.Fatalf("round trip should return original eino tool, got %T", back)
	}
}

func TestEinoToCoreToolWithoutMetadata(t *testing.T) {
	core, err := FromEinoTool(context.Background(), &fakeEinoTool{
		info: &schema.ToolInfo{Name: "plain", Desc: "d"},
	})
	if err != nil {
		t.Fatalf("FromEinoTool: %v", err)
	}
	if _, ok := GetMetadata(core); ok {
		t.Fatal("GetMetadata should report absence when Extra has no metadata")
	}
	if core.Definition().Parameters != nil {
		t.Fatalf("expected nil Parameters, got %+v", core.Definition().Parameters)
	}
}

func TestEinoBaseToolOnlyExecuteErrors(t *testing.T) {
	core, err := FromEinoTool(context.Background(), &fakeEinoBaseTool{
		info: &schema.ToolInfo{Name: "info-only"},
	})
	if err != nil {
		t.Fatalf("FromEinoTool: %v", err)
	}
	if _, err := core.Execute(context.Background(), "{}"); err == nil {
		t.Fatal("Execute on BaseTool-only tool should error")
	}
}

func TestEinoStreamableToolExecuteJoinsChunks(t *testing.T) {
	core, err := FromEinoTool(context.Background(), &fakeEinoStreamableTool{
		info: &schema.ToolInfo{Name: "streamy"},
	})
	if err != nil {
		t.Fatalf("FromEinoTool: %v", err)
	}
	out, err := core.Execute(context.Background(), "{}")
	if err != nil || out != "abc" {
		t.Fatalf("Execute: out=%q err=%v", out, err)
	}
}

func TestEinoAdapterErrors(t *testing.T) {
	ctx := context.Background()
	if _, err := ToEinoTool(nil); err == nil {
		t.Fatal("ToEinoTool(nil) should error")
	}
	if _, err := FromEinoTool(ctx, nil); err == nil {
		t.Fatal("FromEinoTool(nil) should error")
	}
	if _, _, err := EinoToolInfoToDefinition(nil); err == nil {
		t.Fatal("EinoToolInfoToDefinition(nil) should error")
	}

	wantErr := errors.New("boom")
	core, err := FromEinoTool(ctx, &fakeEinoTool{
		info: &schema.ToolInfo{Name: "bad"},
		run:  func(context.Context, string) (string, error) { return "", wantErr },
	})
	if err != nil {
		t.Fatalf("FromEinoTool: %v", err)
	}
	if _, err := core.Execute(ctx, "{}"); !errors.Is(err, wantErr) {
		t.Fatalf("Execute error should propagate, got %v", err)
	}

	// Info 失败时构造即失败。
	if _, err := FromEinoTool(ctx, &fakeEinoToolWithInfoError{}); err == nil {
		t.Fatal("FromEinoTool with failing Info should error")
	}
}

type fakeEinoToolWithInfoError struct{}

func (f *fakeEinoToolWithInfoError) Info(_ context.Context) (*schema.ToolInfo, error) {
	return nil, fmt.Errorf("no info")
}
