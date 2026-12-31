package agent

import (
	"fmt"
	"sort"
	"sync"

	"github.com/flint-way/core/policy"
)

// PermissionGate 是 Agent 的权限/审批状态面：权限模式、会话级
// 白名单、高风险工具集合与审批串行锁，从 Agent 运行态中抽出，
// Agent 以匿名嵌入持有它（ag.PermissionMode / ag.SetPermissionMode
// 等提升访问与复合字面量键不变）。
//
// 与 presenter 审批语义对齐（presenter/approval.go 跨端契约）：
//   - L2_CRITICAL 逐次审批、永不可记住（rememberable 恒假，
//     presenter 归约层还会强制纠正产生端写错）；
//   - L1_ELEVATED 可记住：fast 模式首批后整会话放行（ScopeFastL1），
//     或按工具名/作用域加入会话白名单；
//   - 审批串行化（confirmMu）：并发 L1 只弹一次框，批准后其余
//     在锁内重检白名单直接放行，与 presenter 审批队列队首语义一致。
type PermissionGate struct {
	// 高风险工具集合（需要人工确认）；nil 表示用默认集合。
	// riskyMu 保护 riskyTools 的并发读写：SetRiskyTools（设置页）
	// 与工具执行/风控判定（loop 并发）可同时发生，无锁读写 map
	// 会触发 concurrent map read/write fatal。外部一律经快照访问。
	riskyMu    sync.RWMutex
	riskyTools map[string]bool

	// 权限模式与会话级白名单；permMu 保护两者，confirmMu 串行化
	// 审批弹窗本身（与 permMu 分开：等用户决策期间不阻塞模式读取）。
	permMu         sync.RWMutex
	confirmMu      sync.Mutex
	PermissionMode string
	sessionAllowed map[string]bool
}

// defaultRiskyTools 默认需要人工确认的工具。
var defaultRiskyTools = policy.DefaultRiskyTools()

// lockApproval 串行化一次审批判定+弹窗，返回解锁函数。
// 审批完成后立即解锁，不阻塞后续并发工具执行。
func (g *PermissionGate) lockApproval() func() {
	g.confirmMu.Lock()
	return g.confirmMu.Unlock
}

// needsConfirm 判定一次 L1/L2 工具调用是否需要人工确认，并返回
// 判定所依据的当前权限模式。调用方须持有 lockApproval，使并发
// L1 在首条批准（fast 整会话放行）后重检白名单直接放行。
func (g *PermissionGate) needsConfirm(dec PolicyDecision, toolName string) (bool, string) {
	mode := g.GetPermissionMode()
	if dec.Tier == RiskL2Critical {
		// L2 极高危操作：无论 Auto/Fast/Ask 模式、无论是否加入过
		// 白名单，都必须强制逐次人工确认（presenter: 不可记住）。
		return true, mode
	}
	if mode == PermissionAuto {
		return false, mode
	}
	if mode == PermissionFast && g.IsFastL1Granted() {
		return false, mode
	}
	if g.isSessionAllowed(toolName) {
		return false, mode
	}
	if dec.ScopeKey != "" && g.isSessionAllowed(dec.ScopeKey) {
		return false, mode
	}
	return true, mode
}

// rememberable 报告该判定是否允许「记住此选择」：只对可会话信任
// 的 L1 开放，L2 恒假。与 presenter PendingApproval.Rememberable
// 同一口径，产生端与归约端双重把关。
func (g *PermissionGate) rememberable(dec PolicyDecision) bool {
	return dec.AllowSessionTrust && dec.Tier == RiskL1Elevated
}

// SetPermissionMode 切换权限模式（readonly / ask / fast / auto）。
func (g *PermissionGate) SetPermissionMode(mode string) error {
	switch mode {
	case PermissionReadOnly, PermissionAsk, PermissionFast, PermissionAuto:
	default:
		return fmt.Errorf("无效权限模式: %s", mode)
	}
	g.permMu.Lock()
	g.PermissionMode = mode
	g.permMu.Unlock()
	return nil
}

// GetPermissionMode 返回当前权限模式。
func (g *PermissionGate) GetPermissionMode() string {
	g.permMu.RLock()
	defer g.permMu.RUnlock()
	if g.PermissionMode == "" {
		return PermissionAsk
	}
	return g.PermissionMode
}

// AllowToolForSession 将指定工具加入当前会话的免确认白名单。
func (g *PermissionGate) AllowToolForSession(name string) {
	if name == "" {
		return
	}
	g.permMu.Lock()
	if g.sessionAllowed == nil {
		g.sessionAllowed = make(map[string]bool)
	}
	g.sessionAllowed[name] = true
	g.permMu.Unlock()
}

// AllowScopeForSession 将特定作用域（如 "run_command:go" 或 "write_file:workspace"）加入本会话免审批白名单。
func (g *PermissionGate) AllowScopeForSession(scopeKey string) {
	g.AllowToolForSession(scopeKey)
}

// GrantFastL1ForSession 在当前会话一键放行全部 L1_ELEVATED 非高危操作（L2 极高危仍逐次审批）。
func (g *PermissionGate) GrantFastL1ForSession() {
	g.AllowToolForSession(ScopeFastL1)
}

// IsFastL1Granted 返回当前会话是否已解锁“全部非高危(L1)放行”。
func (g *PermissionGate) IsFastL1Granted() bool {
	return g.isSessionAllowed(ScopeFastL1)
}

func (g *PermissionGate) isSessionAllowed(name string) bool {
	g.permMu.RLock()
	defer g.permMu.RUnlock()
	return g.sessionAllowed[name]
}

// ClearSessionAllowed 清空本会话已放行的工具白名单。
func (g *PermissionGate) ClearSessionAllowed() {
	g.permMu.Lock()
	g.sessionAllowed = make(map[string]bool)
	g.permMu.Unlock()
}

// GetSessionAllowed 返回当前会话已放行的工具名列表。
func (g *PermissionGate) GetSessionAllowed() []string {
	g.permMu.RLock()
	defer g.permMu.RUnlock()
	out := make([]string, 0, len(g.sessionAllowed))
	for k, v := range g.sessionAllowed {
		if v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// risky 返回工具是否被标记为高风险（需要人工确认）。
func (g *PermissionGate) risky(name string) bool {
	g.riskyMu.RLock()
	defer g.riskyMu.RUnlock()
	if g.riskyTools == nil {
		return defaultRiskyTools[name]
	}
	return g.riskyTools[name]
}

// riskyToolsSnapshot 返回自定义高风险集合的副本（nil 表示用默认集合）。
// 调用方（风控判定/子 agent 派生/策略回放）拿到独立 map，
// 与并发 SetRiskyTools 互不干扰。
func (g *PermissionGate) riskyToolsSnapshot() map[string]bool {
	g.riskyMu.RLock()
	defer g.riskyMu.RUnlock()
	if g.riskyTools == nil {
		return nil
	}
	cp := make(map[string]bool, len(g.riskyTools))
	for k, v := range g.riskyTools {
		cp[k] = v
	}
	return cp
}

// SetRiskyTools 设置需要人工确认的工具集合（nil 恢复默认）。
// 并发安全：新集合在锁外构造、锁内整体替换，读者永不见半成品 map。
func (g *PermissionGate) SetRiskyTools(names []string) {
	var next map[string]bool
	if names != nil {
		next = make(map[string]bool, len(names))
		for _, n := range names {
			next[n] = true
		}
	}
	g.riskyMu.Lock()
	g.riskyTools = next
	g.riskyMu.Unlock()
}

// GetRiskyTools 返回当前受控的高风险工具列表。
func (g *PermissionGate) GetRiskyTools() []string {
	src := g.riskyToolsSnapshot()
	if src == nil {
		src = defaultRiskyTools
	}
	out := make([]string, 0, len(src))
	for k, v := range src {
		if v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}
