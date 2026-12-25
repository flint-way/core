package agent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/log"
	"github.com/flint-way/core/sandbox"
)

type StagedAction = sandbox.StagedAction
type CommitResult = sandbox.CommitResult
type CommitOutcome = sandbox.CommitOutcome
type DryRunManager = sandbox.DryRunManager

var NewDryRunManager = sandbox.NewDryRunManager

func summarizeStagedCall(name, rawArgs string) string {
	return sandbox.SummarizeStagedCall(name, rawArgs)
}
func (a *Agent) SetDryRun(v bool) {
	if a.DryRun == nil {
		a.DryRun = NewDryRunManager()
	}
	a.DryRun.SetEnabled(v)
}

// IsDryRun 返回当前是否处于预演沙箱模式。
func (a *Agent) IsDryRun() bool {
	return a.DryRun != nil && a.DryRun.IsEnabled()
}

// ListStaged 返回当前暂存待提交的变更列表。
func (a *Agent) ListStaged() []StagedAction {
	if a.DryRun == nil {
		return nil
	}
	return a.DryRun.List()
}

// StageForTest 直接向暂存队列追加一条动作（供包外测试/桥接使用，不经策略评估）。
func (a *Agent) StageForTest(act StagedAction) StagedAction {
	if a.DryRun == nil {
		a.DryRun = NewDryRunManager()
	}
	if act.ID == "" {
		act.ID = fmt.Sprintf("stg-test-%d", time.Now().UnixNano())
	}
	if act.Summary == "" {
		act.Summary = summarizeStagedCall(act.Tool, act.Arguments)
	}
	if act.CreatedAt.IsZero() {
		act.CreatedAt = time.Now()
	}
	return a.DryRun.StageRaw(act)
}

// DiscardStaged 丢弃所有暂存的变更。
func (a *Agent) DiscardStaged() int {
	if a.DryRun == nil {
		return 0
	}
	return a.DryRun.Discard()
}

// CommitStaged 按 FIFO 顺序原子取出并执行所有暂存变更，返回每条的执行结果。
//
// 兼容包装：只需要逐条结果的老调用方使用；需要验证/回滚明细请用 CommitStagedVerified。
func (a *Agent) CommitStaged(ctx context.Context) ([]CommitResult, error) {
	outcome, err := a.CommitStagedVerified(ctx)
	if err != nil {
		return nil, err
	}
	if outcome == nil {
		return nil, nil
	}
	return outcome.Results, nil
}

// CommitStagedVerified 执行全部暂存变更，并在配置了 Verifier 时把"验证通过"作为提交的事务后置条件：
//
//  1. 记录文件快照栈深度（事务起点）；
//  2. FIFO 执行全部暂存操作；
//  3. 若 Verifier != nil，运行项目验证命令（go test / npm test …）；
//  4. 验证失败且 on_fail=rollback → FileHistoryUndoTo(起点) 把本次提交涉及的全部文件恢复到提交前，
//     每条 CommitResult 标记 RolledBack=true，磁盘回到事务起点，对话保留完整记录供模型下一轮自修；
//  5. 验证失败且 on_fail=keep → 只报告，不回滚；
//  6. Verifier == nil → 行为与之前完全一致。
//
// 注意：只有走 FileSandbox 的工具（write/edit/move/copy/delete/mkdir/multi_edit）才会进快照栈；
// run_command 等不经快照栈的操作无法被回滚，RollbackDetails 会如实反映"实际恢复了哪些文件"。
func (a *Agent) CommitStagedVerified(ctx context.Context) (*CommitOutcome, error) {
	a.runMu.Lock()
	defer a.runMu.Unlock()

	if a.DryRun == nil {
		return nil, nil
	}
	if a.GetPermissionMode() == PermissionReadOnly {
		return nil, fmt.Errorf("当前处于只读模式（Read-Only），禁止提交暂存变更；请先切换至 ask 或 auto 模式")
	}
	actions := a.DryRun.TakeAll()
	if len(actions) == 0 {
		return nil, nil
	}
	a.emitEvent(EventDryRun, DryRunEventData{Phase: "committing", CommitCount: len(actions), Staged: actions})

	timeout := a.ToolTimeout
	if timeout <= 0 {
		timeout = defaultSingleToolTimeout
	}

	// 事务起点：在此之后由工具写入的文件快照都属于本次提交。
	mark := 0
	if a.FileHistoryMark != nil {
		mark = a.FileHistoryMark()
	}

	results := make([]CommitResult, 0, len(actions))
	executed := 0
	for _, act := range actions {
		cr := CommitResult{
			ID:      act.ID,
			Tool:    act.Tool,
			Summary: act.Summary,
		}
		call := ToolCall{
			ID:   act.ID,
			Type: "function",
			Function: Function{
				Name:      act.Tool,
				Arguments: act.Arguments,
			},
		}
		dec := a.EvaluateToolRisk(call)
		if dec.Tier == RiskL3Forbidden {
			cr.Error = "安全策略硬拦截（禁止执行）：" + dec.Reason
			a.RecordAudit(act.Tool, dec.Tier, "forbidden", dec.Reason, act.Arguments)
			a.RecordTrace(TraceEvent{Type: "dryrun_committed", Tool: act.Tool, Status: "forbidden", Detail: cr.Error})
			results = append(results, cr)
			continue
		}

		t, err := a.registry.GetTool(act.Tool)
		if err != nil {
			cr.Error = err.Error()
			a.RecordTrace(TraceEvent{Type: "dryrun_committed", Tool: act.Tool, Status: "error", Detail: err.Error()})
			results = append(results, cr)
			continue
		}

		execCtx, cancel := context.WithTimeout(ctx, timeout)
		out, execErr, panicked := safeExecuteTool(t, execCtx, act.Arguments)
		cancel()
		executed++

		if panicked {
			cr.Error = fmt.Sprintf("panic: %v", execErr)
			a.RecordAudit(act.Tool, dec.Tier, "error", cr.Error, act.Arguments)
			a.RecordTrace(TraceEvent{Type: "dryrun_committed", Tool: act.Tool, Status: "panic", Detail: cr.Error})
		} else if execErr != nil {
			cr.Error = execErr.Error()
			a.RecordAudit(act.Tool, dec.Tier, "error", cr.Error, act.Arguments)
			a.RecordTrace(TraceEvent{Type: "dryrun_committed", Tool: act.Tool, Status: "error", Detail: cr.Error})
		} else {
			cr.Output = truncLong(out, 2000)
			a.RecordAudit(act.Tool, dec.Tier, "committed", act.Summary, act.Arguments)
			a.RecordTrace(TraceEvent{Type: "dryrun_committed", Tool: act.Tool, Status: "ok", Detail: act.Summary})
		}
		results = append(results, cr)
	}

	if a.ToolCache != nil {
		a.ToolCache.InvalidateAll("dryrun_commit")
	}

	outcome := &CommitOutcome{Results: results}
	if a.Verifier == nil || executed == 0 {
		a.emitEvent(EventDryRun, DryRunEventData{Phase: "committed", CommitCount: executed})
		return outcome, nil
	}

	// ---- 事务后置条件：项目验证 ----
	vres := a.Verifier.Verify(ctx, a.WorkDir)
	outcome.Verify = &vres
	a.RecordTrace(TraceEvent{Type: "dryrun_verify", Status: map[bool]string{true: "ok", false: "failed"}[vres.OK],
		DurationMs: vres.DurationMs, Detail: describeVerifier(a.Verifier) + " | " + firstLine(vres.Output)})
	vcopy := vres
	a.emitEvent(EventDryRun, DryRunEventData{Phase: "verify", CommitCount: executed, Verify: &vcopy})

	if vres.OK {
		a.emitEvent(EventDryRun, DryRunEventData{Phase: "committed", CommitCount: executed, Verify: &vcopy})
		return outcome, nil
	}

	// 验证失败：按配置决定是否回滚
	var rollback bool
	switch v := a.Verifier.(type) {
	case *CommandVerifier:
		rollback = v.Config.RollbackOnFail()
	case *StaticVerifier:
		rollback = v.RollbackOnFail()
	default:
		rollback = true
	}
	if !rollback || a.FileHistoryUndoTo == nil {
		if a.FileHistoryUndoTo == nil && rollback {
			outcome.RollbackErrors = append(outcome.RollbackErrors, "未绑定文件快照回滚钩子（FileHistoryUndoTo），无法自动回滚；请手动检查工作区")
		}
		a.emitEvent(EventDryRun, DryRunEventData{Phase: "rollback", CommitCount: executed, Verify: &vcopy,
			RollbackErrors: outcome.RollbackErrors})
		return outcome, nil
	}

	restored, errs := a.FileHistoryUndoTo(mark)
	outcome.RolledBack = len(errs) == 0
	outcome.RollbackDetails = restored
	outcome.RollbackErrors = errs
	for i := range results {
		if results[i].Error == "" {
			results[i].RolledBack = true
		}
	}
	a.RecordAudit("dryrun_commit", RiskL1Elevated, "rolled_back", "验证失败，已回滚本次提交的全部文件变更", vres.Output)
	a.RecordTrace(TraceEvent{Type: "dryrun_rollback", Status: map[bool]string{true: "ok", false: "partial"}[len(errs) == 0],
		Detail: fmt.Sprintf("restored=%d errors=%d verify=%s", len(restored), len(errs), vres.Err)})
	log.Warn("预演提交验证失败，已回滚", "restored", len(restored), "errors", len(errs), "verify_err", vres.Err)
	a.emitEvent(EventDryRun, DryRunEventData{Phase: "rollback", CommitCount: executed, Verify: &vcopy,
		RolledBack: outcome.RolledBack, RollbackDetails: restored, RollbackErrors: errs})

	// 把失败输出作为一条 tool 消息追加到上下文，模型下一轮能看到"改了什么 → 为什么失败 → 已回滚"
	a.appendVerifyFailureMessage(vres, restored, errs)
	a.autoRememberLesson(AutoLesson{
		Category: "pitfall",
		Key:      "verify_rollback:" + firstLineOr(vres.Command, 80),
		Lesson: fmt.Sprintf("预演提交「%s」验证失败已回滚（%s）；下次改到相关文件时先跑该验证命令，或拆分提交以定位失败文件。",
			firstLineOr(vres.Command, 80), firstLineOr(vres.Err, 120)),
		Tags: []string{"dryrun", "rollback", "verify"},
	})

	return outcome, nil
}

// appendVerifyFailureMessage 把验证失败与回滚明细写进对话上下文（role=tool，无需配对 tool_call），
// 让模型在下一轮据此自修，而不需要用户复述。
func (a *Agent) appendVerifyFailureMessage(vres VerifyResult, restored, errs []string) {
	var sb strings.Builder
	sb.WriteString("【预演提交已回滚】本次提交后运行项目验证命令失败，涉及文件已恢复到提交前状态。\n")
	sb.WriteString("验证命令: " + vres.Command + "\n")
	if vres.Err != "" {
		sb.WriteString("结果: " + vres.Err + "\n")
	}
	sb.WriteString(fmt.Sprintf("回滚: 恢复 %d 个文件", len(restored)))
	if len(errs) > 0 {
		sb.WriteString(fmt.Sprintf("，%d 个文件回滚失败需人工处理", len(errs)))
	}
	sb.WriteString("\n")
	if len(errs) > 0 {
		sb.WriteString("回滚失败项:\n" + strings.Join(errs, "\n") + "\n")
	}
	sb.WriteString("验证输出（尾部）:\n" + lastLines(vres.Output, 60))
	a.Messages = append(a.Messages, Message{
		Role:    "tool",
		Message: sb.String(),
	})
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func lastLines(s string, n int) string {
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	if len(lines) <= n {
		return s
	}
	return strings.Join(lines[len(lines)-n:], "\n")
}
