package recipe

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// 占位语法刻意极窄：只有 {{event.字段}} 与 {{steps.N.output}}。
// 无函数、无管道、无运算——模板不是表达式引擎。
var placeholderRe = regexp.MustCompile(`\{\{\s*([a-z]+(?:\.[A-Za-z0-9_-]+)+)\s*\}\}`)

// checkPlaceholders 校验字符串里每个 {{...}} 都是合法占位，
// 且 steps 引用指向已完成的先前步骤（stepIdx 为当前步序，
// notify 模板传 len(steps) 表示可引用全部）。
func checkPlaceholders(s string, stepIdx int) error {
	rest := s
	for {
		i := strings.Index(rest, "{{")
		if i < 0 {
			return nil
		}
		loc := placeholderRe.FindStringSubmatchIndex(rest[i:])
		if loc == nil || loc[0] != 0 {
			return fmt.Errorf("非法占位语法（仅支持 {{event.字段}} / {{steps.N.output}}）")
		}
		ref := rest[i+loc[2] : i+loc[3]]
		if err := checkRef(ref, stepIdx); err != nil {
			return err
		}
		rest = rest[i+loc[1]:]
	}
}

func checkRef(ref string, stepIdx int) error {
	parts := strings.Split(ref, ".")
	switch parts[0] {
	case "event":
		if len(parts) != 2 {
			return fmt.Errorf("非法占位 {{%s}}", ref)
		}
	case "steps":
		if len(parts) != 3 || parts[2] != "output" {
			return fmt.Errorf("非法占位 {{%s}}", ref)
		}
		n, err := strconv.Atoi(parts[1])
		if err != nil || n < 0 || n >= stepIdx {
			return fmt.Errorf("占位 {{%s}} 引用了不存在或未执行的步骤", ref)
		}
	default:
		return fmt.Errorf("非法占位 {{%s}}：根只能是 event 或 steps", ref)
	}
	return nil
}

// render 把占位替换为事件字段 / 先前步骤输出。缺失字段渲染为
// 空串而不是报错：事件字段本就可能缺席，过滤器负责把关。
func render(s string, ev Event, outputs []string) string {
	return placeholderRe.ReplaceAllStringFunc(s, func(m string) string {
		ref := placeholderRe.FindStringSubmatch(m)[1]
		parts := strings.Split(ref, ".")
		switch parts[0] {
		case "event":
			return ev.Fields[parts[1]]
		case "steps":
			n, _ := strconv.Atoi(parts[1])
			if n >= 0 && n < len(outputs) {
				return outputs[n]
			}
		}
		return ""
	})
}

func renderValue(v any, ev Event, outputs []string) any {
	switch t := v.(type) {
	case string:
		return render(t, ev, outputs)
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = renderValue(item, ev, outputs)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, item := range t {
			out[k] = renderValue(item, ev, outputs)
		}
		return out
	default:
		return v
	}
}
