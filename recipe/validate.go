package recipe

import (
	"fmt"
	"strings"
	"time"

	"github.com/flint-way/core/scheduler"
)

const maxSteps = 32

var filterOps = map[string]bool{
	"eq": true, "ne": true, "contains": true,
	"prefix": true, "exists": true, "not_exists": true,
}

// Validate 校验配方结构与静态约束。不依赖宿主环境的部分都在
// 这里查完：白名单包含关系、bound 参数字面量、占位语法、
// 触发器表达式合法性。宿主相关的权限交集在运行时查。
func (r *Recipe) Validate() error {
	if r.Version != SchemaVersion {
		return fmt.Errorf("recipe: 不支持的 schema 版本 %d（当前 %d）", r.Version, SchemaVersion)
	}
	if strings.TrimSpace(r.ID) == "" {
		return fmt.Errorf("recipe: id 不能为空")
	}
	if strings.TrimSpace(r.Name) == "" {
		return fmt.Errorf("recipe: name 不能为空")
	}
	if err := r.Trigger.validate(); err != nil {
		return err
	}
	for i, f := range r.Filters {
		if strings.TrimSpace(f.Field) == "" {
			return fmt.Errorf("recipe: filters[%d].field 不能为空", i)
		}
		if !filterOps[f.Op] {
			return fmt.Errorf("recipe: filters[%d] 不支持的 op %q", i, f.Op)
		}
	}
	if len(r.Tools) == 0 {
		return fmt.Errorf("recipe: tools 白名单不能为空")
	}
	whitelist := make(map[string]bool, len(r.Tools))
	for _, name := range r.Tools {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("recipe: tools 含空工具名")
		}
		if name == notifyReserved {
			return fmt.Errorf("recipe: notify 是占位字段不是工具，请用顶层 notify 声明")
		}
		whitelist[name] = true
	}
	if len(r.Steps) == 0 || len(r.Steps) > maxSteps {
		return fmt.Errorf("recipe: steps 数量须在 1..%d", maxSteps)
	}
	for i, s := range r.Steps {
		if err := s.validate(i, whitelist); err != nil {
			return err
		}
	}
	if r.Notify != nil {
		if strings.TrimSpace(r.Notify.Channel) == "" || strings.TrimSpace(r.Notify.Template) == "" {
			return fmt.Errorf("recipe: notify.channel 与 notify.template 不能为空")
		}
		if err := checkPlaceholders(r.Notify.Template, len(r.Steps)); err != nil {
			return fmt.Errorf("recipe: notify.template: %w", err)
		}
	}
	return nil
}

func (t Trigger) validate() error {
	switch t.Kind {
	case TriggerManual:
	case TriggerCron:
		if _, err := scheduler.ParseSchedule(t.Schedule); err != nil {
			return fmt.Errorf("recipe: 无效 cron 表达式 %q: %w", t.Schedule, err)
		}
	case TriggerInterval:
		d, err := time.ParseDuration(t.Schedule)
		if err != nil || d <= 0 {
			return fmt.Errorf("recipe: interval schedule 须为正 duration，得到 %q", t.Schedule)
		}
	case TriggerEvent:
		if strings.TrimSpace(t.Event) == "" {
			return fmt.Errorf("recipe: event 触发器须声明 event 名")
		}
	case TriggerWebhook:
	default:
		return fmt.Errorf("recipe: 不支持的触发器种类 %q", t.Kind)
	}
	return nil
}

func (s Step) validate(idx int, whitelist map[string]bool) error {
	if !whitelist[s.Tool] {
		return fmt.Errorf("recipe: steps[%d] 工具 %q 不在白名单 tools 中", idx, s.Tool)
	}
	bound := make(map[string]bool, len(s.Bound))
	for _, name := range s.Bound {
		v, ok := s.Params[name]
		if !ok {
			return fmt.Errorf("recipe: steps[%d] bound 参数 %q 未在 params 中声明", idx, name)
		}
		str, isStr := v.(string)
		if !isStr || strings.TrimSpace(str) == "" {
			return fmt.Errorf("recipe: steps[%d] bound 参数 %q 须为非空字符串字面量", idx, name)
		}
		if strings.Contains(str, "{{") {
			return fmt.Errorf("recipe: steps[%d] bound 参数 %q 禁止占位模板，必须写死", idx, name)
		}
		bound[name] = true
	}
	// append_file 的 path 必须是静态绑定，这是无人值守写例外
	// 的全部前提；content 可以来自占位（前序只读步骤输出）。
	if s.Tool == AppendTool {
		if !bound["path"] {
			return fmt.Errorf("recipe: steps[%d] append_file 的 path 必须列入 bound 静态绑定", idx)
		}
		if _, ok := s.Params["content"]; !ok {
			return fmt.Errorf("recipe: steps[%d] append_file 缺 content 参数", idx)
		}
	}
	for name, v := range s.Params {
		if bound[name] {
			continue
		}
		if err := checkValuePlaceholders(v, idx); err != nil {
			return fmt.Errorf("recipe: steps[%d].params.%s: %w", idx, name, err)
		}
	}
	return nil
}

func checkValuePlaceholders(v any, stepIdx int) error {
	switch t := v.(type) {
	case string:
		return checkPlaceholders(t, stepIdx)
	case []any:
		for _, item := range t {
			if err := checkValuePlaceholders(item, stepIdx); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, item := range t {
			if err := checkValuePlaceholders(item, stepIdx); err != nil {
				return err
			}
		}
	}
	return nil
}
