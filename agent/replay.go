package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/flint-way/core/replay"
	"github.com/flint-way/core/tool"
)

type ReplayOptions = replay.ReplayOptions
type ReplayResult = replay.ReplayResult
type ReplayDiff = replay.ReplayDiff

var (
	ToolSeqFromMessages      = replay.ToolSeqFromMessages
	FilesTouchedFromMessages = replay.FilesTouchedFromMessages
	DiffReplays              = replay.DiffReplays
	extractTaskFromTrace     = replay.ExtractTaskFromTrace
	ngramJaccard             = replay.NgramJaccard
)

func (a *Agent) replayStoreDir() string {
	return filepath.Join(a.traceDir(), "replays")
}

// RecordReplay 把回放结果落盘到 <traceDir>/replays/<replay_id>.json。
func (a *Agent) RecordReplay(res ReplayResult) {
	replay.RecordReplay(a.replayStoreDir(), res)
}

// ListReplays 返回已持久化的回放 id（按修改时间倒序，最多 limit 条）。
func (a *Agent) ListReplays(limit int) []string {
	return replay.ListReplays(a.replayStoreDir(), limit)
}

// GetReplay 读取一个已持久化的回放结果。
func (a *Agent) GetReplay(id string) (ReplayResult, bool) {
	return replay.GetReplay(a.replayStoreDir(), id)
}

// OriginRunAsReplay 把一条原始 run 的轨迹投影成 ReplayResult，使其能与回放直接 diff。
func (a *Agent) OriginRunAsReplay(runID string) (ReplayResult, error) {
	events, err := a.ReadTrace(runID)
	if err != nil {
		return ReplayResult{}, err
	}
	res := ReplayResult{ReplayID: runID, OriginRun: runID, Task: extractTaskFromTrace(events)}
	var tokens int64
	var cost float64
	var firstTS, lastTS time.Time
	for _, ev := range events {
		if firstTS.IsZero() || ev.Timestamp.Before(firstTS) {
			firstTS = ev.Timestamp
		}
		if ev.Timestamp.After(lastTS) {
			lastTS = ev.Timestamp
		}
		switch ev.Type {
		case "llm_request", "llm_response", "run_started":
			if ev.Model != "" && res.Model == "" {
				res.Model = ev.Model
			}
		}
		tokens += int64(ev.Tokens)
		if ev.Type == "tool_completed" && ev.Tool != "" {
			res.ToolSeq = append(res.ToolSeq, ev.Tool)
		}
		if ev.Type == "dryrun_rollback" || ev.Type == "run_finished" {
			if ev.StopReason != "" {
				res.StopReason = ev.StopReason
			}
		}
		if ev.Type == "cost" {
			var ce CostEvent
			if json.Unmarshal([]byte(ev.Detail), &ce) == nil {
				cost += ce.RequestCost
			}
		}
	}
	res.Tokens = tokens
	res.CostUSD = cost
	res.Steps = len(res.ToolSeq)
	if !lastTS.IsZero() && !firstTS.IsZero() {
		res.DurationMs = lastTS.Sub(firstTS).Milliseconds()
	}
	if res.Task == "" {
		res.Task = a.findUserPromptForRun(runID)
	}
	res.FilesTouched = replay.FilesTouchedFromTrace(events)
	return res, nil
}

func (a *Agent) findUserPromptForRun(runID string) string {
	for i := len(a.Messages) - 1; i >= 0; i-- {
		if a.Messages[i].Role == "user" {
			if txt := strings.TrimSpace(a.Messages[i].Message); txt != "" {
				return txt
			}
		}
	}
	return ""
}

func (a *Agent) newReplayChild(opt ReplayOptions) (*Agent, error) {
	child := &Agent{
		SystemPrompt:        a.SystemPrompt,
		Model:               a.Model,
		BaseUrl:             a.BaseUrl,
		ApiKey:              a.ApiKey,
		Client:              a.Client,
		WorkDir:             a.WorkDir,
		AuditLogPath:        a.AuditLogPath,
		MaxStep:             a.MaxStep,
		AdaptiveSteps:       a.AdaptiveSteps,
		StepExtendSize:      a.StepExtendSize,
		MaxHistory:          a.MaxHistory,
		MaxContextTokens:    a.MaxContextTokens,
		ModelContextWindow:  a.ModelContextWindow,
		CompactTriggerRatio: a.CompactTriggerRatio,
		CompactTargetRatio:  a.CompactTargetRatio,
		EnablePromptCache:   a.EnablePromptCache,
		PromptCacheTTL:      a.PromptCacheTTL,
		Profile:             a.Profile,
		EnableFileMentions:  a.EnableFileMentions,
		ToolTimeout:         a.ToolTimeout,
		ToolMaxRetries:      a.ToolMaxRetries,
		PermissionMode:      PermissionAuto,
		sessionAllowed:      map[string]bool{},
		Metrics:             NewMetrics(),
		Cost:                NewCostTracker(CostLimits{}),
		Events:              a.Events,
		TraceDir:            a.TraceDir,
		DisableTrace:        true,
		riskyTools:          a.riskyToolsSnapshot(),
		registry:            tool.NewToolRegistry(),
		Messages:            []Message{{Role: "system", Message: a.SystemPrompt}},
	}
	if opt.Model != "" {
		child.Model = opt.Model
	}
	if opt.SystemPrompt != "" {
		child.SystemPrompt = opt.SystemPrompt
		child.Messages[0].Message = opt.SystemPrompt
	}
	if opt.MaxSteps > 0 {
		child.MaxStep = int64(opt.MaxSteps)
	}
	if a.registry != nil {
		allow := map[string]bool{}
		for _, n := range opt.ToolSet {
			if n = strings.TrimSpace(n); n != "" {
				allow[n] = true
			}
		}
		for name, t := range a.registry.GetAllTools() {
			if _, isSub := t.(*SubAgentTool); isSub {
				continue
			}
			if len(allow) > 0 && !allow[name] {
				continue
			}
			_ = child.registry.Register(t)
		}
	}
	child.runCtrl = &runControl{startedAt: time.Now()}
	child.SetInteractionHandler(nil)
	child.AuditLogPath = filepath.Join(a.replayStoreDir(), "audit.jsonl")
	return child, nil
}

// ReplayTrace 读取某次 run 的轨迹，提取用户任务，在隔离环境真跑一遍并返回可对比指标。
func (a *Agent) ReplayTrace(ctx context.Context, runID string, opt ReplayOptions) (*ReplayResult, error) {
	a.runMu.Lock()
	defer a.runMu.Unlock()

	events, err := a.ReadTrace(runID)
	if err != nil {
		return nil, fmt.Errorf("读取轨迹失败: %w", err)
	}
	task := strings.TrimSpace(extractTaskFromTrace(events))
	if task == "" {
		task = strings.TrimSpace(a.findUserPromptForRun(runID))
	}
	if task == "" {
		return nil, fmt.Errorf("轨迹 %s 中未找到用户任务（需要 user_prompt 事件，或当前会话中有 user 消息）", runID)
	}

	replayID := fmt.Sprintf("rp-%d-%s", time.Now().UnixMilli(), sanitizeScratchFilePart(runID))
	child, err := a.newReplayChild(opt)
	if err != nil {
		return nil, err
	}
	child.runCtrl.runID = replayID

	var wt *WorktreeSession
	if opt.Worktree {
		wt, err = CreateWorktree(ctx, a.WorkDir, "replay")
		if err != nil {
			return nil, fmt.Errorf("创建回放 worktree 失败: %w", err)
		}
		child.WorkDir = wt.Path
	}

	start := time.Now()
	answer, runErr := child.Run(ctx, task)
	snap := child.Metrics.Snapshot()
	res := &ReplayResult{
		ReplayID:     replayID,
		OriginRun:    runID,
		Task:         task,
		Model:        child.Model,
		SystemPrompt: truncate(firstLine(child.SystemPrompt), 200),
		ToolSet:      opt.ToolSet,
		Tokens:       snap.TotalTokens,
		CostUSD:      snap.CostUSD,
		DurationMs:   time.Since(start).Milliseconds(),
		StopReason:   "stop",
		Answer:       truncate(answer, 2000),
		ToolSeq:      ToolSeqFromMessages(child.Messages),
		Steps:        len(ToolSeqFromMessages(child.Messages)),
		FilesTouched: FilesTouchedFromMessages(child.Messages),
		CreatedAt:    time.Now(),
	}
	res.Steps = int(snap.TotalRequests)
	if res.Steps == 0 {
		res.Steps = len(res.ToolSeq)
	}
	if runErr != nil {
		res.Error = runErr.Error()
		res.StopReason = "error"
		if IsInterrupted(runErr) {
			res.StopReason = "interrupted"
		}
	}
	if wt != nil {
		res.WorktreeBranch = wt.Branch
		res.WorktreeDiff, _ = WorktreeDiff(ctx, wt.Path)
		if opt.KeepWorktree {
			res.WorktreePath = wt.Path
		} else {
			_ = RemoveWorktree(ctx, a.WorkDir, wt.Path, wt.Branch)
		}
	}

	a.RecordReplay(*res)
	status := "error"
	if runErr == nil {
		status = "ok"
	}
	a.RecordTrace(TraceEvent{
		Type:   "replay_completed",
		Status: status,
		Model:  res.Model,
		Detail: fmt.Sprintf("origin=%s steps=%d tokens=%d cost=%.6f worktree=%v", runID, res.Steps, res.Tokens, res.CostUSD, opt.Worktree),
	})
	a.emitEvent(EventDryRun, DryRunEventData{Phase: "replay", CommitCount: res.Steps})
	a.autoRememberLesson(AutoLesson{
		Category: "replay",
		Key:      "replay:" + runID,
		Lesson: fmt.Sprintf("回放 %s → %s：%s，model=%s，steps=%d，tokens=%d，tools=%s",
			runID, replayID, res.StopReason, res.Model, res.Steps, res.Tokens, strings.Join(res.ToolSeq, "→")),
		Tags: []string{"replay", res.StopReason, res.Model},
	})
	return res, nil
}

// ReplayAndCompare 用原始参数和 opt 各回放一次，返回两条结果与 diff。
func (a *Agent) ReplayAndCompare(ctx context.Context, runID string, opt ReplayOptions) (*ReplayResult, *ReplayResult, *ReplayDiff, error) {
	base, err := a.ReplayTrace(ctx, runID, ReplayOptions{Worktree: opt.Worktree, KeepWorktree: opt.KeepWorktree})
	if err != nil {
		return nil, nil, nil, err
	}
	variant, err := a.ReplayTrace(ctx, runID, opt)
	if err != nil {
		return base, nil, nil, err
	}
	diff := DiffReplays(*base, *variant)
	return base, variant, &diff, nil
}

// ReplayDiffOrigin 把原始 run 投影成 ReplayResult 再与回放 diff。
func (a *Agent) ReplayDiffOrigin(replayRes ReplayResult) (ReplayDiff, error) {
	origin, err := a.OriginRunAsReplay(replayRes.OriginRun)
	if err != nil {
		return ReplayDiff{}, err
	}
	return DiffReplays(origin, replayRes), nil
}
