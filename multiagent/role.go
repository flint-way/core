package multiagent

import (
	"sort"
	"strings"
	"sync"
)

// RoleSpec 定义可扩展的多智能体 Actor 角色规范。
type RoleSpec struct {
	Name           string   `json:"name"`
	Description    string   `json:"description"`
	SystemPrompt   string   `json:"system_prompt"`
	AllowedTools   []string `json:"allowed_tools,omitempty"`
	DeniedTools    []string `json:"denied_tools,omitempty"`
	MaxSteps       int64    `json:"max_steps,omitempty"`
	PreferredModel string   `json:"preferred_model,omitempty"`
	UseWorktree    bool     `json:"use_worktree,omitempty"`
	MaxDepth       int      `json:"max_depth,omitempty"`
}

// RoleRegistry 管理动态可扩展的 Actor 角色注册表。
type RoleRegistry struct {
	mu    sync.RWMutex
	roles map[string]RoleSpec
}

// NewRoleRegistry 创建并预装默认常用角色（coordinator / researcher / coder / reviewer / auditor）。
func NewRoleRegistry() *RoleRegistry {
	r := &RoleRegistry{
		roles: make(map[string]RoleSpec),
	}
	for _, spec := range DefaultSpecialists() {
		r.Register(RoleSpec{
			Name:         spec.Name,
			Description:  spec.RoleDesc,
			SystemPrompt: spec.SystemPrompt,
			AllowedTools: spec.AllowedTools,
			UseWorktree:  spec.Name == "coder",
			MaxDepth:     2,
		})
	}
	r.Register(RoleSpec{
		Name:         "coordinator",
		Description:  "动态任务板与 Actor 协同总控",
		SystemPrompt: "你是协调者，负责拆解任务到共享任务板、派发专业 Actor 并汇总验收结果。",
		MaxDepth:     2,
	})
	return r
}

// Register 注册或更新角色规范。
func (r *RoleRegistry) Register(spec RoleSpec) {
	name := strings.ToLower(strings.TrimSpace(spec.Name))
	if name == "" {
		return
	}
	spec.Name = name
	r.mu.Lock()
	r.roles[name] = spec
	r.mu.Unlock()
}

// Get 查询角色规范。
func (r *RoleRegistry) Get(name string) (RoleSpec, bool) {
	r.mu.RLock()
	spec, ok := r.roles[strings.ToLower(strings.TrimSpace(name))]
	r.mu.RUnlock()
	return spec, ok
}

// List 按名称排序返回全部已注册角色。
func (r *RoleRegistry) List() []RoleSpec {
	r.mu.RLock()
	out := make([]RoleSpec, 0, len(r.roles))
	for _, sp := range r.roles {
		out = append(out, sp)
	}
	r.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
