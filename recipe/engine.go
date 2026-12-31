package recipe

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/flint-way/core/tool"
)

// Config 是宿主注入的运行环境。零值 fail-closed：无工具目录、
// 无权限上限则任何步骤都被拒绝；Inbox/Confirmations 缺省用
// 内存实现（重启即忘，生产宿主应注入文件/SQLite 实现）。
type Config struct {
	// Tools 是宿主工具目录（名 -> 工具）。append_file 不在此列，
	// 由引擎内置执行。
	Tools map[string]tool.Tool
	// AllowedTools 是宿主权限上限，与配方白名单取交集。
	AllowedTools []string
	// AppendDir 是 append_file 唯一可写的本地目录；为空禁用落盘。
	AppendDir string
	Inbox     Inbox
	// Confirmations 记录社区配方首跑确认。
	Confirmations ConfirmationStore
	// Approver 在有人值守运行非只读工具前逐项批准；nil 即拒绝。
	Approver func(Step) bool
	Now      func() time.Time
}

// Engine 执行 E1 配方。并发安全：可被多个触发源同时调用。
type Engine struct {
	cfg  Config
	sink *appendSink
	seq  atomic.Uint64
}

func NewEngine(cfg Config) *Engine {
	if cfg.Inbox == nil {
		cfg.Inbox = &MemoryInbox{}
	}
	if cfg.Confirmations == nil {
		cfg.Confirmations = NewMemoryConfirmations()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	e := &Engine{cfg: cfg}
	if cfg.AppendDir != "" {
		e.sink = &appendSink{dir: cfg.AppendDir}
	}
	return e
}

// Inbox 返回引擎的隔离收件箱（宿主读取展示用）。
func (e *Engine) Inbox() Inbox { return e.cfg.Inbox }

// Confirm 记录用户对某配方指纹的首跑确认。宿主应在展示
// ConfirmationRequest 并获用户同意后调用。
func (e *Engine) Confirm(fingerprint string) error {
	return e.cfg.Confirmations.Confirm(fingerprint)
}

// RunOptions 控制单次运行。
type RunOptions struct {
	// Attended 表示有人值守（用户手动运行）。false 即无人值守：
	// 只读 + 收件箱 + append_file 例外，动态改参全拒。
	Attended bool
	// Overrides 是调用方/模型给出的动态参数覆盖（步序 -> 参数）。
	// bound 参数与无人值守覆盖会被拒绝并记入收件箱。
	Overrides map[int]map[string]any
}

// StepOutput 是一步的执行结果。
type StepOutput struct {
	Tool   string `json:"tool"`
	Output string `json:"output,omitempty"`
	Error  string `json:"error,omitempty"`
}

// Result 是一次运行的结局。Status 见 Status* 常量；
// needs_confirmation 时 Confirmation 非空，宿主展示后调
// Engine.Confirm 再重跑。
type Result struct {
	Status       string               `json:"status"`
	Reason       string               `json:"reason,omitempty"`
	Outputs      []StepOutput         `json:"outputs,omitempty"`
	Confirmation *ConfirmationRequest `json:"confirmation,omitempty"`
	NotifyDraft  bool                 `json:"notify_draft,omitempty"`
	EntryID      string               `json:"entry_id,omitempty"`
}

// Run 执行一次配方。流程：校验 -> 触发匹配 -> 静态过滤 ->
// 社区首跑确认 -> 权限交集预检 -> 顺序执行 -> 结果进收件箱。
// 除配方本身非法（返回 error）外，所有结局都记入隔离收件箱，
// 包括被过滤与被拒绝——拒绝原因对用户可见，不静默。
func (e *Engine) Run(ctx context.Context, r *Recipe, ev Event, opts RunOptions) (*Result, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	if !matchTrigger(r.Trigger, ev) {
		return e.record(r, &Result{Status: StatusFiltered,
			Reason: fmt.Sprintf("触发器不匹配：配方 %s，事件 %s/%s", r.Trigger.Kind, ev.Kind, ev.Name)})
	}
	if idx := matchFilters(r.Filters, ev); idx >= 0 {
		return e.record(r, &Result{Status: StatusFiltered,
			Reason: fmt.Sprintf("静态过滤未通过：filters[%d] %s %s %q", idx, r.Filters[idx].Field, r.Filters[idx].Op, r.Filters[idx].Value)})
	}
	if r.EffectiveSource() == SourceCommunity && !e.cfg.Confirmations.Confirmed(Fingerprint(r)) {
		return e.record(r, &Result{Status: StatusNeedsConfirmation,
			Reason:       "社区配方首次运行需人工确认",
			Confirmation: confirmationRequest(r)})
	}
	if err := checkOverrides(r, opts.Overrides, opts.Attended); err != nil {
		return e.record(r, &Result{Status: StatusDenied, Reason: err.Error()})
	}
	if err := e.checkStepPermission(r, opts.Attended); err != nil {
		return e.record(r, &Result{Status: StatusDenied, Reason: err.Error()})
	}

	res := &Result{Status: StatusOK}
	outputs := make([]string, 0, len(r.Steps))
	for i, s := range r.Steps {
		out, err := e.execStep(ctx, s, ev, outputs, opts.Overrides[i])
		outputs = append(outputs, out)
		so := StepOutput{Tool: s.Tool, Output: out}
		if err != nil {
			so.Error = err.Error()
			res.Outputs = append(res.Outputs, so)
			res.Status = StatusError
			res.Reason = fmt.Sprintf("steps[%d] %s 执行失败: %v", i, s.Tool, err)
			return e.record(r, res)
		}
		res.Outputs = append(res.Outputs, so)
	}

	if r.Notify != nil {
		// notify 占位降级：只生成收件箱草稿，绝不真实发送。
		draft := &Draft{Channel: r.Notify.Channel, Text: render(r.Notify.Template, ev, outputs)}
		if err := e.appendEntry(r, EntryNotifyDraft, StatusOK, "notify 降级为草稿（未发送）", nil, draft); err != nil {
			res.Status = StatusError
			res.Reason = err.Error()
			return e.record(r, res)
		}
		res.NotifyDraft = true
	}
	return e.record(r, res)
}

func (e *Engine) execStep(ctx context.Context, s Step, ev Event, outputs []string, overrides map[string]any) (string, error) {
	params := make(map[string]any, len(s.Params))
	for name, v := range s.Params {
		params[name] = renderValue(v, ev, outputs)
	}
	for name, v := range overrides {
		params[name] = v
	}
	if s.Tool == AppendTool {
		path, _ := params["path"].(string)
		content, _ := params["content"].(string)
		if content == "" {
			if raw, err := json.Marshal(params["content"]); err == nil {
				content = string(raw)
			}
		}
		return e.sink.append(path, content)
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return "", err
	}
	return e.cfg.Tools[s.Tool].Execute(ctx, string(raw))
}

// record 把结局写入隔离收件箱并回填 EntryID。收件箱写入失败
// 时把状态降为 error 呈现，不静默吞掉。
func (e *Engine) record(r *Recipe, res *Result) (*Result, error) {
	id, err := e.appendEntryWithID(r, EntryRun, res.Status, res.Reason, res.Outputs, nil)
	if err != nil {
		res.Status = StatusError
		res.Reason = "写入隔离收件箱失败: " + err.Error()
		return res, nil
	}
	res.EntryID = id
	return res, nil
}

func (e *Engine) appendEntry(r *Recipe, kind, status, summary string, outputs []StepOutput, draft *Draft) error {
	_, err := e.appendEntryWithID(r, kind, status, summary, outputs, draft)
	return err
}

func (e *Engine) appendEntryWithID(r *Recipe, kind, status, summary string, outputs []StepOutput, draft *Draft) (string, error) {
	now := e.cfg.Now()
	id := fmt.Sprintf("%d-%d", now.UnixNano(), e.seq.Add(1))
	err := e.cfg.Inbox.Append(Entry{
		ID: id, At: now, RecipeID: r.ID, Kind: kind,
		Status: status, Summary: summary, Outputs: outputs, Draft: draft,
	})
	return id, err
}
