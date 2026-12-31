package recipe

import (
	"fmt"
	"sort"

	"github.com/flint-way/core/tool"
)

// EffectiveTools 计算权限交集：配方白名单 ∩ 宿主上限。
// 无人值守时再收窄到只读工具 + 内置 append_file。
// 结果排序后返回，供确认界面明示与测试断言。
func EffectiveTools(r *Recipe, hostAllowed []string, unattended bool, catalog map[string]tool.Tool) []string {
	host := make(map[string]bool, len(hostAllowed))
	for _, name := range hostAllowed {
		host[name] = true
	}
	var out []string
	for _, name := range r.Tools {
		if !host[name] {
			continue
		}
		if unattended && name != AppendTool && !isReadOnly(catalog[name]) {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// isReadOnly 判断工具是否声明为只读无副作用。未注册或未声明
// 元数据一律按非只读处理（fail-closed，与 policy 对未知工具
// 默认 L1 的口径一致）。
func isReadOnly(t tool.Tool) bool {
	meta, ok := tool.GetMetadata(t)
	return ok && meta.ReadOnly && !meta.SideEffect && !meta.MutatesFS
}

// checkStepPermission 在执行前对全部步骤做权限预检：任一步
// 不过整单拒绝，不产生部分副作用。attended 时非只读工具还需
// 宿主 Approver 逐项批准；无 Approver 则拒绝（不默认放行）。
func (e *Engine) checkStepPermission(r *Recipe, attended bool) error {
	host := make(map[string]bool, len(e.cfg.AllowedTools))
	for _, name := range e.cfg.AllowedTools {
		host[name] = true
	}
	for i, s := range r.Steps {
		if !host[s.Tool] {
			return fmt.Errorf("steps[%d] 工具 %q 不在宿主权限上限内（交集为空，禁止提权）", i, s.Tool)
		}
		if s.Tool == AppendTool {
			if e.cfg.AppendDir == "" {
				return fmt.Errorf("steps[%d] append_file 需要宿主配置本地落盘目录", i)
			}
			continue
		}
		t, ok := e.cfg.Tools[s.Tool]
		if !ok || t == nil {
			return fmt.Errorf("steps[%d] 工具 %q 未在宿主目录注册", i, s.Tool)
		}
		if isReadOnly(t) {
			continue
		}
		if !attended {
			return fmt.Errorf("steps[%d] 工具 %q 非只读，无人值守禁止执行", i, s.Tool)
		}
		if e.cfg.Approver == nil || !e.cfg.Approver(s) {
			return fmt.Errorf("steps[%d] 工具 %q 非只读，未获人工批准", i, s.Tool)
		}
	}
	return nil
}

// checkOverrides 校验调用方/模型动态参数覆盖：bound 参数任何
// 覆盖都拒绝；无人值守时任何覆盖都拒绝（参数只能来自配方）。
func checkOverrides(r *Recipe, overrides map[int]map[string]any, attended bool) error {
	for idx, params := range overrides {
		if idx < 0 || idx >= len(r.Steps) {
			return fmt.Errorf("参数覆盖指向不存在的 steps[%d]", idx)
		}
		if !attended && len(params) > 0 {
			return fmt.Errorf("无人值守禁止动态改参（steps[%d]）", idx)
		}
		bound := make(map[string]bool, len(r.Steps[idx].Bound))
		for _, name := range r.Steps[idx].Bound {
			bound[name] = true
		}
		for name := range params {
			if bound[name] {
				return fmt.Errorf("steps[%d] 参数 %q 为静态绑定，禁止动态修改", idx, name)
			}
		}
	}
	return nil
}
