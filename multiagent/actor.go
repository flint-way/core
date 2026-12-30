package multiagent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/flint-way/core/store"
)

// ActorContext 携带子 Actor 身份信息，用于全链路风控审批与抢占透传。
type ActorContext struct {
	AgentID     string
	Role        string
	ParentRunID string
}

type actorContextKey struct{}

// WithActorContext 将 Actor 身份注入 context。
func WithActorContext(ctx context.Context, ac ActorContext) context.Context {
	return context.WithValue(ctx, actorContextKey{}, ac)
}

// ActorContextFrom 从 context 中提取 Actor 身份信息。
func ActorContextFrom(ctx context.Context) (ActorContext, bool) {
	if ctx == nil {
		return ActorContext{}, false
	}
	ac, ok := ctx.Value(actorContextKey{}).(ActorContext)
	return ac, ok && ac.AgentID != ""
}

// TaskBoard 封装基于 store.TaskBoardStore 的共享任务板原语。
type TaskBoard struct {
	store store.TaskBoardStore
}

// NewTaskBoard 创建共享任务板。
func NewTaskBoard(st store.TaskBoardStore) *TaskBoard {
	return &TaskBoard{store: st}
}

func (b *TaskBoard) CreateTask(ctx context.Context, task *store.BoardTaskRecord) error {
	if b == nil || b.store == nil {
		return errors.New("multiagent: TaskBoardStore is nil")
	}
	return b.store.CreateTask(ctx, task)
}

func (b *TaskBoard) ClaimTask(ctx context.Context, taskID, ownerAgentID string, expectedVersion int64) error {
	if b == nil || b.store == nil {
		return errors.New("multiagent: TaskBoardStore is nil")
	}
	return b.store.ClaimTask(ctx, taskID, ownerAgentID, expectedVersion)
}

func (b *TaskBoard) CompleteTask(ctx context.Context, taskID, artifact string) error {
	if b == nil || b.store == nil {
		return errors.New("multiagent: TaskBoardStore is nil")
	}
	return b.store.UpdateStatus(ctx, taskID, store.BoardTaskStatusDone, artifact)
}

func (b *TaskBoard) FailTask(ctx context.Context, taskID, reason string) error {
	if b == nil || b.store == nil {
		return errors.New("multiagent: TaskBoardStore is nil")
	}
	return b.store.UpdateStatus(ctx, taskID, store.BoardTaskStatusFailed, reason)
}

func (b *TaskBoard) ListTasks(ctx context.Context, rootRunID string) ([]*store.BoardTaskRecord, error) {
	if b == nil || b.store == nil {
		return nil, errors.New("multiagent: TaskBoardStore is nil")
	}
	return b.store.ListTasks(ctx, rootRunID)
}

// ListReadyTasks 返回所有前置依赖均已完成的 open 任务。
func (b *TaskBoard) ListReadyTasks(ctx context.Context, rootRunID string) ([]*store.BoardTaskRecord, error) {
	all, err := b.ListTasks(ctx, rootRunID)
	if err != nil {
		return nil, err
	}
	doneSet := make(map[string]bool, len(all))
	for _, t := range all {
		if t.Status == store.BoardTaskStatusDone {
			doneSet[t.ID] = true
		}
	}
	var ready []*store.BoardTaskRecord
	for _, t := range all {
		if t.Status != store.BoardTaskStatusOpen {
			continue
		}
		depsOK := true
		for _, dep := range t.Deps {
			if !doneSet[dep] {
				depsOK = false
				break
			}
		}
		if depsOK {
			ready = append(ready, t)
		}
	}
	return ready, nil
}

// Mailbox 实现持久化 + 内存响应式唤醒通道的点对点异步消息总线（严禁轮询）。
type Mailbox struct {
	store store.MailboxStore
	mu    sync.RWMutex
	subs  map[string]chan *store.AgentMessageRecord
}

// NewMailbox 创建异步消息总线。
func NewMailbox(st store.MailboxStore) *Mailbox {
	return &Mailbox{
		store: st,
		subs:  make(map[string]chan *store.AgentMessageRecord),
	}
}

// Subscribe 订阅指定 agentID 的实时响应式消息通道。
func (m *Mailbox) Subscribe(agentID string) <-chan *store.AgentMessageRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ch, ok := m.subs[agentID]; ok {
		return ch
	}
	ch := make(chan *store.AgentMessageRecord, 32)
	m.subs[agentID] = ch
	return ch
}

// Unsubscribe 取消订阅并关闭通道。
func (m *Mailbox) Unsubscribe(agentID string) {
	m.mu.Lock()
	ch, ok := m.subs[agentID]
	if ok {
		delete(m.subs, agentID)
		close(ch)
	}
	m.mu.Unlock()
}

// Send 落库消息并立即非阻塞唤醒目标 Actor 订阅通道。
func (m *Mailbox) Send(ctx context.Context, msg *store.AgentMessageRecord) error {
	if m == nil || m.store == nil {
		return errors.New("multiagent: MailboxStore is nil")
	}
	if msg.ID == "" {
		msg.ID = fmt.Sprintf("msg-%d", time.Now().UnixNano())
	}
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = time.Now().UTC()
	}
	if err := m.store.Send(ctx, msg); err != nil {
		return err
	}
	m.mu.RLock()
	ch, ok := m.subs[msg.ToAgent]
	if ok {
		select {
		case ch <- msg:
		default:
		}
	}
	m.mu.RUnlock()
	return nil
}

func (m *Mailbox) Pending(ctx context.Context, toAgent string, limit int) ([]*store.AgentMessageRecord, error) {
	if m == nil || m.store == nil {
		return nil, errors.New("multiagent: MailboxStore is nil")
	}
	return m.store.ListPending(ctx, toAgent, limit)
}

func (m *Mailbox) Ack(ctx context.Context, messageID string) error {
	if m == nil || m.store == nil {
		return errors.New("multiagent: MailboxStore is nil")
	}
	return m.store.Ack(ctx, messageID)
}

// SpawnSpec 描述动态启动单个 Actor 的参数。
type SpawnSpec struct {
	AgentID     string
	RootRunID   string
	ParentRunID string
	Role        string
	Task        string
	WorkDir     string
	UseWorktree bool
}

// ActorResult 描述单个 Actor 的最终执行结果。
type ActorResult struct {
	AgentID string
	Role    string
	Status  string // done | failed | cancelled
	Output  string
	Err     error
}

// ActorRunner 定义单个 Actor 的执行体回调。
type ActorRunner func(ctx context.Context, spec SpawnSpec, mb *Mailbox, board *TaskBoard) (string, error)

// maxCoordinatorResults 是 Coordinator 结果表上限（FIFO 淘汰）。
const maxCoordinatorResults = 256

// Coordinator 管理动态 Actor 群组的生成、通信、级联抢占与等待收敛。
type Coordinator struct {
	rootRunID string
	board     *TaskBoard
	mailbox   *Mailbox
	roles     *RoleRegistry
	runner    ActorRunner

	mu           sync.Mutex
	cancels      map[string]context.CancelFunc
	results      map[string]ActorResult
	resultsOrder []string // 插入序，供结果表有界 FIFO 淘汰
	wg           sync.WaitGroup
}

// NewCoordinator 创建动态 Actor 协同协调器。
func NewCoordinator(rootRunID string, board *TaskBoard, mailbox *Mailbox, roles *RoleRegistry, runner ActorRunner) *Coordinator {
	if roles == nil {
		roles = NewRoleRegistry()
	}
	return &Coordinator{
		rootRunID: rootRunID,
		board:     board,
		mailbox:   mailbox,
		roles:     roles,
		runner:    runner,
		cancels:   make(map[string]context.CancelFunc),
		results:   make(map[string]ActorResult),
	}
}

// Spawn 异步启动一个具名 Actor 并注入 ActorContext。
func (c *Coordinator) Spawn(ctx context.Context, spec SpawnSpec) (string, error) {
	if c.runner == nil {
		return "", errors.New("multiagent: ActorRunner is nil")
	}
	if strings.TrimSpace(spec.AgentID) == "" {
		spec.AgentID = fmt.Sprintf("%s-%d", spec.Role, time.Now().UnixNano())
	}
	if spec.RootRunID == "" {
		spec.RootRunID = c.rootRunID
	}

	actorCtx, cancel := context.WithCancel(WithActorContext(ctx, ActorContext{
		AgentID:     spec.AgentID,
		Role:        spec.Role,
		ParentRunID: spec.ParentRunID,
	}))

	c.mu.Lock()
	c.cancels[spec.AgentID] = cancel
	c.mu.Unlock()

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		defer func() {
			cancel()
			c.mu.Lock()
			delete(c.cancels, spec.AgentID)
			c.mu.Unlock()
		}()

		out, err := c.runner(actorCtx, spec, c.mailbox, c.board)
		status := "done"
		if err != nil {
			if errors.Is(err, context.Canceled) || actorCtx.Err() != nil {
				status = "cancelled"
			} else {
				status = "failed"
			}
		}
		c.mu.Lock()
		if _, exists := c.results[spec.AgentID]; !exists {
			c.resultsOrder = append(c.resultsOrder, spec.AgentID)
		}
		c.results[spec.AgentID] = ActorResult{
			AgentID: spec.AgentID,
			Role:    spec.Role,
			Status:  status,
			Output:  out,
			Err:     err,
		}
		// 结果表有界：超限 FIFO 淘汰最旧结果，防长驻 Coordinator 无界增长。
		for len(c.results) > maxCoordinatorResults && len(c.resultsOrder) > 0 {
			oldest := c.resultsOrder[0]
			c.resultsOrder = c.resultsOrder[1:]
			delete(c.results, oldest)
		}
		c.mu.Unlock()
	}()

	return spec.AgentID, nil
}

// SendMessage 通过 Mailbox 向指定 Actor 发送异步消息。
func (c *Coordinator) SendMessage(ctx context.Context, fromAgent, toAgent, kind, payload string) error {
	return c.mailbox.Send(ctx, &store.AgentMessageRecord{
		RootRunID: c.rootRunID,
		FromAgent: fromAgent,
		ToAgent:   toAgent,
		Kind:      kind,
		Payload:   payload,
	})
}

// CancelAgent 取消单个活跃 Actor。
func (c *Coordinator) CancelAgent(agentID string) bool {
	c.mu.Lock()
	cancel, ok := c.cancels[agentID]
	c.mu.Unlock()
	if ok && cancel != nil {
		cancel()
		return true
	}
	return false
}

// PreemptAll 级联抢占并中止当前全部活跃子 Actor。
func (c *Coordinator) PreemptAll() int {
	c.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(c.cancels))
	for _, fn := range c.cancels {
		if fn != nil {
			cancels = append(cancels, fn)
		}
	}
	c.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
	return len(cancels)
}

// WaitAll 等待全部已派发 Actor 完成或取消，返回聚合结果。
func (c *Coordinator) WaitAll(ctx context.Context) map[string]ActorResult {
	done := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
		c.PreemptAll()
		<-done
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]ActorResult, len(c.results))
	for k, v := range c.results {
		out[k] = v
	}
	return out
}
