package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// JobSpec 描述单个定时自动化任务的配置与最近运行状态。
type JobSpec struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Schedule   string            `json:"schedule"`
	Prompt     string            `json:"prompt"`
	Enabled    bool              `json:"enabled"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	LastRunAt  time.Time         `json:"last_run_at,omitempty"`
	NextRunAt  time.Time         `json:"next_run_at,omitempty"`
	LastStatus string            `json:"last_status,omitempty"` // ok | error
	LastError  string            `json:"last_error,omitempty"`
}

// Event 描述定时任务触发过程中的状态变化事件。
type Event struct {
	JobID     string    `json:"job_id"`
	JobName   string    `json:"job_name"`
	Phase     string    `json:"phase"` // start | done | error
	Output    string    `json:"output,omitempty"`
	Error     string    `json:"error,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

// RunnerFunc 定义调度器触发任务时执行的回调（通常由端侧调用 Agent.Run）。
type RunnerFunc func(ctx context.Context, job JobSpec) (string, error)

type entry struct {
	spec  JobSpec
	sched Schedule
}

// ErrJobAlreadyRunning 表示同一任务已有一次执行在途，本次触发被防重拒绝。
var ErrJobAlreadyRunning = errors.New("scheduler: 任务正在运行中，拒绝重复触发")

// defaultStopTimeout 是 Stop 等待调度循环退出的上限：runner 若忽略
// ctx 取消而挂死，Stop 有界返回而非无限等待（在途执行靠防重表
// 保证重启循环后同任务不双跑）。
const defaultStopTimeout = 5 * time.Second

// Scheduler 是纯 Go、线程安全的轻量级本地定时调度原语。
type Scheduler struct {
	mu      sync.RWMutex
	jobs    map[string]*entry
	running map[string]bool // 在途执行防重表（jobID -> 运行中）
	runner  RunnerFunc
	onEvent func(Event)
	now     func() time.Time

	loopMu sync.Mutex
	cancel context.CancelFunc
	doneCh chan struct{}
}

// New 创建调度器实例。
func New(runner RunnerFunc) *Scheduler {
	return &Scheduler{
		jobs:    make(map[string]*entry),
		running: make(map[string]bool),
		runner:  runner,
		now:     time.Now,
	}
}

// SetOnEvent 设置调度事件监听器。
func (s *Scheduler) SetOnEvent(fn func(Event)) {
	s.mu.Lock()
	s.onEvent = fn
	s.mu.Unlock()
}

// SetClock 注入时钟函数（主要用于确定性单元测试）。
func (s *Scheduler) SetClock(now func() time.Time) {
	if now == nil {
		return
	}
	s.mu.Lock()
	s.now = now
	s.mu.Unlock()
}

func cloneJob(j JobSpec) JobSpec {
	if j.Metadata != nil {
		cp := make(map[string]string, len(j.Metadata))
		for k, v := range j.Metadata {
			cp[k] = v
		}
		j.Metadata = cp
	}
	return j
}

// Add 添加或更新定时任务；若 NextRunAt 为零值则自动计算下一次触发时间。
func (s *Scheduler) Add(job JobSpec) error {
	job.ID = strings.TrimSpace(job.ID)
	if job.ID == "" {
		return fmt.Errorf("job id 不能为空")
	}
	sched, err := ParseSchedule(job.Schedule)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if job.NextRunAt.IsZero() && job.Enabled {
		job.NextRunAt = sched.Next(s.now())
	}
	s.jobs[job.ID] = &entry{spec: cloneJob(job), sched: sched}
	return nil
}

// Remove 移除指定 ID 的任务。
func (s *Scheduler) Remove(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.jobs[id]; !ok {
		return false
	}
	delete(s.jobs, id)
	return true
}

// SetEnabled 启用或暂停指定任务，并在重新启用时刷新 NextRunAt。
func (s *Scheduler) SetEnabled(id string, enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.jobs[id]
	if !ok {
		return fmt.Errorf("未找到任务: %s", id)
	}
	e.spec.Enabled = enabled
	if enabled {
		e.spec.NextRunAt = e.sched.Next(s.now())
	}
	return nil
}

// Get 查询单个任务快照。
func (s *Scheduler) Get(id string) (JobSpec, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.jobs[id]
	if !ok {
		return JobSpec{}, false
	}
	return cloneJob(e.spec), true
}

// List 返回按 ID 排序的全部任务快照。
func (s *Scheduler) List() []JobSpec {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]JobSpec, 0, len(s.jobs))
	for _, e := range s.jobs {
		out = append(out, cloneJob(e.spec))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// RunNow 立即执行指定任务一次（无论当前是否到期）。
func (s *Scheduler) RunNow(ctx context.Context, id string) (string, error) {
	s.mu.RLock()
	e, ok := s.jobs[id]
	if !ok {
		s.mu.RUnlock()
		return "", fmt.Errorf("未找到任务: %s", id)
	}
	spec := cloneJob(e.spec)
	s.mu.RUnlock()
	return s.executeJob(ctx, spec, false)
}

// Tick 检查当前时钟并触发所有已到期的启用任务。
func (s *Scheduler) Tick(ctx context.Context) {
	s.mu.RLock()
	now := s.now()
	var due []JobSpec
	for _, e := range s.jobs {
		if !e.spec.Enabled || e.spec.NextRunAt.IsZero() {
			continue
		}
		if !e.spec.NextRunAt.After(now) {
			due = append(due, cloneJob(e.spec))
		}
	}
	s.mu.RUnlock()

	for _, job := range due {
		_, _ = s.executeJob(ctx, job, true)
	}
}

func (s *Scheduler) executeJob(ctx context.Context, job JobSpec, advanceNext bool) (out string, err error) {
	// 同任务防重：Tick 与 RunNow、或两次 RunNow 并发触发同一任务时，
	// 只有先到者执行，后到者立即以 ErrJobAlreadyRunning 返回，
	// 绝不双跑（重复副作用/重复投递）。
	s.mu.Lock()
	if s.running == nil {
		s.running = make(map[string]bool)
	}
	if s.running[job.ID] {
		s.mu.Unlock()
		return "", fmt.Errorf("%w: %s", ErrJobAlreadyRunning, job.ID)
	}
	s.running[job.ID] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.running, job.ID)
		s.mu.Unlock()
	}()

	s.mu.RLock()
	runner := s.runner
	onEvent := s.onEvent
	nowFn := s.now
	s.mu.RUnlock()

	startAt := nowFn()
	if onEvent != nil {
		onEvent(Event{JobID: job.ID, JobName: job.Name, Phase: "start", Timestamp: startAt})
	}

	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic recovered: %v", r)
			}
		}()
		if runner != nil {
			out, err = runner(ctx, job)
		}
	}()

	endAt := nowFn()
	s.mu.Lock()
	if e, ok := s.jobs[job.ID]; ok {
		e.spec.LastRunAt = endAt
		if err != nil {
			e.spec.LastStatus = "error"
			e.spec.LastError = err.Error()
		} else {
			e.spec.LastStatus = "ok"
			e.spec.LastError = ""
		}
		if advanceNext {
			e.spec.NextRunAt = e.sched.Next(endAt)
		}
	}
	s.mu.Unlock()

	if onEvent != nil {
		ev := Event{JobID: job.ID, JobName: job.Name, Output: out, Timestamp: endAt}
		if err != nil {
			ev.Phase = "error"
			ev.Error = err.Error()
		} else {
			ev.Phase = "done"
		}
		onEvent(ev)
	}
	return out, err
}

// Start 在后台按 pollInterval 周期轮询并触发到期任务。
func (s *Scheduler) Start(ctx context.Context, pollInterval time.Duration) {
	if pollInterval <= 0 {
		pollInterval = time.Second
	}
	s.loopMu.Lock()
	if s.cancel != nil {
		s.loopMu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	s.cancel = cancel
	s.doneCh = done
	s.loopMu.Unlock()

	go func() {
		defer close(done)
		ticker := time.NewTicker(pollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				s.Tick(runCtx)
			}
		}
	}()
}

// Stop 停止后台调度循环并有界等待退出（上限 defaultStopTimeout）。
// runner 忽略 ctx 挂死时 Stop 仍按时返回，不无限阻塞关机路径。
func (s *Scheduler) Stop() {
	s.StopTimeout(defaultStopTimeout)
}

// StopTimeout 停止后台调度循环，最多等待 timeout；返回循环是否
// 已退出。超时后循环 goroutine 可能仍在途（其 ctx 已取消），
// 同任务防重表保证再次 Start 后不与在途执行双跑。
func (s *Scheduler) StopTimeout(timeout time.Duration) bool {
	s.loopMu.Lock()
	cancel := s.cancel
	done := s.doneCh
	s.cancel = nil
	s.doneCh = nil
	s.loopMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done == nil {
		return true
	}
	if timeout <= 0 {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// IsRunning 返回指定任务当前是否有一次执行在途。
func (s *Scheduler) IsRunning(id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.running[id]
}

// Save 将当前全部任务配置与状态序列化保存到 JSON 文件。
func (s *Scheduler) Save(path string) error {
	jobs := s.List()
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(jobs, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

// Load 从 JSON 文件恢复定时任务列表。
func (s *Scheduler) Load(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var jobs []JobSpec
	if err := json.Unmarshal(data, &jobs); err != nil {
		return err
	}
	for _, j := range jobs {
		if err := s.Add(j); err != nil {
			return err
		}
	}
	return nil
}
