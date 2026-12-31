package recipe

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

// SchemaVersion 是当前配方 Schema 版本。导入时严格校验，
// 未知版本拒绝而不是猜测兼容。
const SchemaVersion = 1

// 配方来源。community 配方首跑强制确认，local（用户自建）不需。
const (
	SourceLocal     = "local"
	SourceCommunity = "community"
)

// 触发器种类。
const (
	TriggerManual   = "manual"
	TriggerCron     = "cron"
	TriggerInterval = "interval"
	TriggerEvent    = "event"
	TriggerWebhook  = "webhook"
)

// AppendTool 是内置只追加落盘工具名，由引擎自身执行，
// 不从宿主工具目录取。notify 不是工具：它是 Schema 占位字段，
// 出现在 steps 里会被校验拒绝。
const AppendTool = "append_file"

const notifyReserved = "notify"

// Recipe 是一份 E1 声明式配方。字段即 Schema，新增字段必须
// 考虑已导入配方的兼容（notify 占位即为此预留）。
type Recipe struct {
	Version int    `json:"version"`
	ID      string `json:"id"`
	Name    string `json:"name"`
	// Source: local | community。缺省按 community 处理（fail-closed，
	// 来源不明就当不可信，首跑确认）。
	Source string `json:"source,omitempty"`
	// Instruction 是自然语言说明，仅供确认界面与列表展示，
	// 引擎不执行。社区配方的 Instruction 按不可信输入处理。
	Instruction string  `json:"instruction,omitempty"`
	Trigger     Trigger `json:"trigger"`
	// Filters 全部通过（AND）才运行。静态字段比较，无表达式。
	Filters []Filter `json:"filters,omitempty"`
	// Tools 是工具白名单。Steps 引用的工具必须在此声明。
	Tools []string `json:"tools"`
	Steps []Step   `json:"steps"`
	// Notify 占位：当前只生成收件箱草稿，不真实发送。
	Notify *Notify `json:"notify,omitempty"`
}

// Trigger 描述配方何时被触发。Schedule 仅 cron/interval 用
// （cron 表达式或 Go duration）；Event 仅 event/webhook 用。
type Trigger struct {
	Kind     string `json:"kind"`
	Schedule string `json:"schedule,omitempty"`
	Event    string `json:"event,omitempty"`
}

// Filter 是一条静态过滤：对事件字段做字面比较。
// Op: eq | ne | contains | prefix | exists | not_exists。
type Filter struct {
	Field string `json:"field"`
	Op    string `json:"op"`
	Value string `json:"value,omitempty"`
}

// Step 是一步固定工具调用。Params 写死在配方里，字符串值可含
// 有限占位 {{event.字段}} / {{steps.N.output}}；Bound 列出的
// 参数名是静态绑定：值必须是字面量（禁占位），运行时任何
// 动态覆盖都被拒绝。
type Step struct {
	Tool   string         `json:"tool"`
	Params map[string]any `json:"params,omitempty"`
	Bound  []string       `json:"bound,omitempty"`
}

// Notify 是外发通知占位声明。Template 可含与 Step 相同的占位。
type Notify struct {
	Channel  string `json:"channel"`
	Template string `json:"template"`
}

// Event 是一次触发的输入。Fields 供静态过滤与占位模板使用。
type Event struct {
	Kind   string
	Name   string
	Fields map[string]string
}

const maxRecipeBytes = 256 << 10

// Parse 解析并校验配方 JSON。未知字段直接拒绝，防止配方
// 携带引擎不理解的语义被静默忽略。
func Parse(raw []byte) (*Recipe, error) {
	if len(raw) > maxRecipeBytes {
		return nil, fmt.Errorf("recipe: 配方超过 %d 字节上限", maxRecipeBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var r Recipe
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("recipe: 解析失败: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("recipe: JSON 后存在多余内容")
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return &r, nil
}

// EffectiveSource 返回归一化来源：缺省/未知一律 community。
func (r *Recipe) EffectiveSource() string {
	if r.Source == SourceLocal {
		return SourceLocal
	}
	return SourceCommunity
}
