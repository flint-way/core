package recipe

import "strings"

// matchTrigger 判断事件是否命中配方触发器。cron/interval 的
// 定时由宿主调度（scheduler/proactive）负责，引擎只核对种类；
// event/webhook 还核对事件名（配方声明了才核对）。
func matchTrigger(t Trigger, ev Event) bool {
	if t.Kind != ev.Kind {
		return false
	}
	if (t.Kind == TriggerEvent || t.Kind == TriggerWebhook) && t.Event != "" {
		return t.Event == ev.Name
	}
	return true
}

// matchFilters 静态过滤 AND 求值。返回首个未通过的过滤器下标，
// 全部通过返回 -1。
func matchFilters(filters []Filter, ev Event) int {
	for i, f := range filters {
		if !matchFilter(f, ev) {
			return i
		}
	}
	return -1
}

func matchFilter(f Filter, ev Event) bool {
	v, ok := ev.Fields[f.Field]
	switch f.Op {
	case "exists":
		return ok && v != ""
	case "not_exists":
		return !ok || v == ""
	case "eq":
		return ok && v == f.Value
	case "ne":
		return !ok || v != f.Value
	case "contains":
		return ok && strings.Contains(v, f.Value)
	case "prefix":
		return ok && strings.HasPrefix(v, f.Value)
	}
	return false
}
