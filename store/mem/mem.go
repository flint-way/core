package mem

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/flint-way/core/presenter"
	"github.com/flint-way/core/store"
)

// Store 提供线程安全的内存存储实现，适用于单元测试与无盘场景。
type Store struct {
	mu          sync.RWMutex
	sessions    map[string]*store.SessionRecord
	messages    map[string][]*store.MessageRecord
	runs        map[string]*store.RunRecord
	milestones  map[string]*store.MilestoneRecord
	checkpoints map[string]*store.CheckpointRecord
	experiences map[string]*store.ExperienceRecord
	tasks       map[string]*store.BoardTaskRecord
	mailbox     map[string]*store.AgentMessageRecord
	evalRuns    map[string]*store.EvalRunRecord
	evalResults map[string][]*store.EvalResultRecord
	audits      []*store.AuditRecord
	traces      map[string][]*store.TraceRecord
	presenter   *presenter.MemoryStore
}

// New 创建空内存存储实例。
func New() *Store {
	return &Store{
		sessions:    make(map[string]*store.SessionRecord),
		messages:    make(map[string][]*store.MessageRecord),
		runs:        make(map[string]*store.RunRecord),
		milestones:  make(map[string]*store.MilestoneRecord),
		checkpoints: make(map[string]*store.CheckpointRecord),
		experiences: make(map[string]*store.ExperienceRecord),
		tasks:       make(map[string]*store.BoardTaskRecord),
		mailbox:     make(map[string]*store.AgentMessageRecord),
		evalRuns:    make(map[string]*store.EvalRunRecord),
		evalResults: make(map[string][]*store.EvalResultRecord),
		traces:      make(map[string][]*store.TraceRecord),
	}
}

// NewBundle 返回基于内存实现的完整 store.Bundle。
func NewBundle() store.Bundle {
	s := New()
	return s.Bundle()
}

// Bundle 返回聚合全部领域接口的 store.Bundle。
func (s *Store) Bundle() store.Bundle {
	s.mu.Lock()
	if s.presenter == nil {
		s.presenter = presenter.NewMemoryStore()
	}
	pres := s.presenter
	s.mu.Unlock()
	return store.Bundle{
		Sessions:    &sessionStore{s: s},
		Runs:        &runStore{s: s},
		Milestones:  &milestoneStore{s: s},
		Checkpoints: &checkpointStore{s: s},
		Experiences: &experienceStore{s: s},
		TaskBoard:   &taskBoardStore{s: s},
		Mailbox:     &mailboxStore{s: s},
		Evals:       &evalStore{s: s},
		Audit:       &auditSink{s: s},
		Traces:      &traceSink{s: s},
		Presenter:   pres,
	}
}

// --- SessionStore ---

type sessionStore struct{ s *Store }

func (st *sessionStore) Create(_ context.Context, rec *store.SessionRecord) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	cp := *rec
	now := time.Now().UTC()
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = now
	}
	if cp.UpdatedAt.IsZero() {
		cp.UpdatedAt = cp.CreatedAt
	}
	st.s.sessions[cp.ID] = &cp
	return nil
}

func (st *sessionStore) Get(_ context.Context, id string) (*store.SessionRecord, error) {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	rec, ok := st.s.sessions[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *rec
	return &cp, nil
}

func (st *sessionStore) List(_ context.Context, limit int) ([]*store.SessionRecord, error) {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	out := make([]*store.SessionRecord, 0, len(st.s.sessions))
	for _, rec := range st.s.sessions {
		cp := *rec
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (st *sessionStore) Delete(_ context.Context, id string) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	if _, ok := st.s.sessions[id]; !ok {
		return store.ErrNotFound
	}
	delete(st.s.sessions, id)
	delete(st.s.messages, id)
	return nil
}

func (st *sessionStore) AppendMessage(_ context.Context, msg *store.MessageRecord) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	if _, ok := st.s.sessions[msg.SessionID]; !ok {
		return store.ErrNotFound
	}
	cp := *msg
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}
	st.s.messages[msg.SessionID] = append(st.s.messages[msg.SessionID], &cp)
	st.s.sessions[msg.SessionID].UpdatedAt = cp.CreatedAt
	return nil
}

func (st *sessionStore) ReplaceMessages(_ context.Context, sessionID string, msgs []*store.MessageRecord) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	if _, ok := st.s.sessions[sessionID]; !ok {
		return store.ErrNotFound
	}
	copied := make([]*store.MessageRecord, 0, len(msgs))
	now := time.Now().UTC()
	for i, m := range msgs {
		cp := *m
		cp.SessionID = sessionID
		if cp.Seq == 0 {
			cp.Seq = i + 1
		}
		if cp.CreatedAt.IsZero() {
			cp.CreatedAt = now
		}
		copied = append(copied, &cp)
	}
	st.s.messages[sessionID] = copied
	st.s.sessions[sessionID].UpdatedAt = now
	return nil
}

func (st *sessionStore) GetMessages(_ context.Context, sessionID string) ([]*store.MessageRecord, error) {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	if _, ok := st.s.sessions[sessionID]; !ok {
		return nil, store.ErrNotFound
	}
	src := st.s.messages[sessionID]
	out := make([]*store.MessageRecord, 0, len(src))
	for _, m := range src {
		cp := *m
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out, nil
}

func (st *sessionStore) SetSummary(_ context.Context, sessionID string, summary string) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	rec, ok := st.s.sessions[sessionID]
	if !ok {
		return store.ErrNotFound
	}
	rec.Summary = summary
	rec.UpdatedAt = time.Now().UTC()
	return nil
}

// --- RunStore ---

type runStore struct{ s *Store }

func (st *runStore) Create(_ context.Context, run *store.RunRecord) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	cp := *run
	now := time.Now().UTC()
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = now
	}
	if cp.UpdatedAt.IsZero() {
		cp.UpdatedAt = cp.CreatedAt
	}
	st.s.runs[cp.ID] = &cp
	return nil
}

func (st *runStore) Get(_ context.Context, id string) (*store.RunRecord, error) {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	rec, ok := st.s.runs[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *rec
	return &cp, nil
}

func (st *runStore) Update(_ context.Context, run *store.RunRecord) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	if _, ok := st.s.runs[run.ID]; !ok {
		return store.ErrNotFound
	}
	cp := *run
	cp.UpdatedAt = time.Now().UTC()
	st.s.runs[cp.ID] = &cp
	return nil
}

func (st *runStore) ListBySession(_ context.Context, sessionID string) ([]*store.RunRecord, error) {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	var out []*store.RunRecord
	for _, r := range st.s.runs {
		if r.SessionID == sessionID {
			cp := *r
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (st *runStore) ListByStatus(_ context.Context, status store.RunStatus, limit int) ([]*store.RunRecord, error) {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	var out []*store.RunRecord
	for _, r := range st.s.runs {
		if r.Status == status {
			cp := *r
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.Before(out[j].UpdatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// --- MilestoneStore ---

type milestoneStore struct{ s *Store }

func (st *milestoneStore) Save(_ context.Context, m *store.MilestoneRecord) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	cp := *m
	cp.UpdatedAt = time.Now().UTC()
	st.s.milestones[cp.ID] = &cp
	return nil
}

func (st *milestoneStore) ListByRun(_ context.Context, runID string) ([]*store.MilestoneRecord, error) {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	var out []*store.MilestoneRecord
	for _, m := range st.s.milestones {
		if m.RunID == runID {
			cp := *m
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out, nil
}

func (st *milestoneStore) UpdateStatus(_ context.Context, id string, status store.MilestoneStatus, handoffJSON string) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	m, ok := st.s.milestones[id]
	if !ok {
		return store.ErrNotFound
	}
	m.Status = status
	m.HandoffJSON = handoffJSON
	m.UpdatedAt = time.Now().UTC()
	return nil
}

// --- CheckpointStore ---

type checkpointStore struct{ s *Store }

func (st *checkpointStore) Save(_ context.Context, cpRec *store.CheckpointRecord) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	cp := *cpRec
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}
	st.s.checkpoints[cp.ID] = &cp
	return nil
}

func (st *checkpointStore) Get(_ context.Context, id string) (*store.CheckpointRecord, error) {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	rec, ok := st.s.checkpoints[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *rec
	return &cp, nil
}

func (st *checkpointStore) ListBySession(_ context.Context, sessionID string) ([]*store.CheckpointRecord, error) {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	var out []*store.CheckpointRecord
	for _, rec := range st.s.checkpoints {
		if rec.SessionID == sessionID {
			cp := *rec
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (st *checkpointStore) Delete(_ context.Context, id string) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	if _, ok := st.s.checkpoints[id]; !ok {
		return store.ErrNotFound
	}
	delete(st.s.checkpoints, id)
	return nil
}

// --- ExperienceStore ---

type experienceStore struct{ s *Store }

func (st *experienceStore) Save(_ context.Context, exp *store.ExperienceRecord) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	cp := *exp
	now := time.Now().UTC()
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = now
	}
	cp.UpdatedAt = now
	if cp.Status == "" {
		cp.Status = store.ExperienceStatusDraft
	}
	st.s.experiences[cp.ID] = &cp
	return nil
}

func (st *experienceStore) Get(_ context.Context, id string) (*store.ExperienceRecord, error) {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	rec, ok := st.s.experiences[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *rec
	return &cp, nil
}

func (st *experienceStore) List(_ context.Context, scope string, status store.ExperienceStatus) ([]*store.ExperienceRecord, error) {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	var out []*store.ExperienceRecord
	for _, rec := range st.s.experiences {
		if scope != "" && rec.Scope != scope {
			continue
		}
		if status != "" && rec.Status != status {
			continue
		}
		cp := *rec
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out, nil
}

func (st *experienceStore) Search(_ context.Context, query string, scope string, status store.ExperienceStatus, limit int) ([]*store.ExperienceRecord, error) {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	q := strings.ToLower(strings.TrimSpace(query))
	var out []*store.ExperienceRecord
	for _, rec := range st.s.experiences {
		if scope != "" && rec.Scope != scope {
			continue
		}
		if status != "" && rec.Status != status {
			continue
		}
		if q != "" {
			hay := strings.ToLower(rec.Title + "\n" + rec.Content + "\n" + strings.Join(rec.Tags, " "))
			if !strings.Contains(hay, q) {
				continue
			}
		}
		cp := *rec
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].HitCount > out[j].HitCount })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (st *experienceStore) UpdateStatus(_ context.Context, id string, status store.ExperienceStatus) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	rec, ok := st.s.experiences[id]
	if !ok {
		return store.ErrNotFound
	}
	rec.Status = status
	rec.UpdatedAt = time.Now().UTC()
	return nil
}

func (st *experienceStore) RecordFeedback(_ context.Context, id string, success bool) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	rec, ok := st.s.experiences[id]
	if !ok {
		return store.ErrNotFound
	}
	if success {
		rec.HitCount++
	} else {
		rec.FailCount++
	}
	rec.UpdatedAt = time.Now().UTC()
	return nil
}

func (st *experienceStore) Delete(_ context.Context, id string) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	if _, ok := st.s.experiences[id]; !ok {
		return store.ErrNotFound
	}
	delete(st.s.experiences, id)
	return nil
}

// --- TaskBoardStore ---

type taskBoardStore struct{ s *Store }

func (st *taskBoardStore) CreateTask(_ context.Context, task *store.BoardTaskRecord) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	cp := *task
	now := time.Now().UTC()
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = now
	}
	cp.UpdatedAt = now
	if cp.Version == 0 {
		cp.Version = 1
	}
	if cp.Status == "" {
		cp.Status = store.BoardTaskStatusOpen
	}
	st.s.tasks[cp.ID] = &cp
	return nil
}

func (st *taskBoardStore) GetTask(_ context.Context, id string) (*store.BoardTaskRecord, error) {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	rec, ok := st.s.tasks[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *rec
	return &cp, nil
}

func (st *taskBoardStore) ListTasks(_ context.Context, rootRunID string) ([]*store.BoardTaskRecord, error) {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	var out []*store.BoardTaskRecord
	for _, t := range st.s.tasks {
		if t.RootRunID == rootRunID {
			cp := *t
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (st *taskBoardStore) ClaimTask(_ context.Context, taskID, ownerAgentID string, expectedVersion int64) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	rec, ok := st.s.tasks[taskID]
	if !ok {
		return store.ErrNotFound
	}
	if rec.Version != expectedVersion || (rec.Status != store.BoardTaskStatusOpen && rec.OwnerAgentID != ownerAgentID) {
		return store.ErrConflict
	}
	rec.OwnerAgentID = ownerAgentID
	rec.Status = store.BoardTaskStatusClaimed
	rec.Version++
	rec.UpdatedAt = time.Now().UTC()
	return nil
}

func (st *taskBoardStore) UpdateStatus(_ context.Context, taskID string, status store.BoardTaskStatus, artifact string) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	rec, ok := st.s.tasks[taskID]
	if !ok {
		return store.ErrNotFound
	}
	rec.Status = status
	if artifact != "" {
		rec.Artifact = artifact
	}
	rec.Version++
	rec.UpdatedAt = time.Now().UTC()
	return nil
}

// --- MailboxStore ---

type mailboxStore struct{ s *Store }

func (st *mailboxStore) Send(_ context.Context, msg *store.AgentMessageRecord) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	cp := *msg
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}
	st.s.mailbox[cp.ID] = &cp
	return nil
}

func (st *mailboxStore) ListPending(_ context.Context, toAgent string, limit int) ([]*store.AgentMessageRecord, error) {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	var out []*store.AgentMessageRecord
	for _, m := range st.s.mailbox {
		if m.ToAgent == toAgent && m.AckedAt == nil {
			cp := *m
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (st *mailboxStore) Ack(_ context.Context, messageID string) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	m, ok := st.s.mailbox[messageID]
	if !ok {
		return store.ErrNotFound
	}
	now := time.Now().UTC()
	m.AckedAt = &now
	return nil
}

// --- EvalStore ---

type evalStore struct{ s *Store }

func (st *evalStore) SaveRun(_ context.Context, run *store.EvalRunRecord) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	cp := *run
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}
	st.s.evalRuns[cp.ID] = &cp
	return nil
}

func (st *evalStore) SaveResult(_ context.Context, res *store.EvalResultRecord) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	cp := *res
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}
	st.s.evalResults[cp.EvalRunID] = append(st.s.evalResults[cp.EvalRunID], &cp)
	return nil
}

func (st *evalStore) GetRun(_ context.Context, id string) (*store.EvalRunRecord, error) {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	rec, ok := st.s.evalRuns[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *rec
	return &cp, nil
}

func (st *evalStore) ListRuns(_ context.Context, suiteID string, limit int) ([]*store.EvalRunRecord, error) {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	var out []*store.EvalRunRecord
	for _, r := range st.s.evalRuns {
		if suiteID != "" && r.SuiteID != suiteID {
			continue
		}
		cp := *r
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (st *evalStore) ListResults(_ context.Context, evalRunID string) ([]*store.EvalResultRecord, error) {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	src := st.s.evalResults[evalRunID]
	out := make([]*store.EvalResultRecord, 0, len(src))
	for _, r := range src {
		cp := *r
		out = append(out, &cp)
	}
	return out, nil
}

// --- AuditSink ---

type auditSink struct{ s *Store }

func (st *auditSink) Write(_ context.Context, rec *store.AuditRecord) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	cp := *rec
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}
	st.s.audits = append(st.s.audits, &cp)
	return nil
}

func (st *auditSink) Query(_ context.Context, q store.AuditQuery) ([]*store.AuditRecord, error) {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	kw := strings.ToLower(strings.TrimSpace(q.Keyword))
	var out []*store.AuditRecord
	for i := len(st.s.audits) - 1; i >= 0; i-- {
		a := st.s.audits[i]
		if q.RunID != "" && a.RunID != q.RunID {
			continue
		}
		if q.ToolName != "" && a.ToolName != q.ToolName {
			continue
		}
		if kw != "" {
			hay := strings.ToLower(a.ToolName + " " + a.Decision + " " + a.ArgsMasked)
			if !strings.Contains(hay, kw) {
				continue
			}
		}
		cp := *a
		out = append(out, &cp)
		if q.Limit > 0 && len(out) >= q.Limit {
			break
		}
	}
	return out, nil
}

// --- TraceSink ---

type traceSink struct{ s *Store }

func (st *traceSink) Write(_ context.Context, rec *store.TraceRecord) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	cp := *rec
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}
	st.s.traces[cp.RunID] = append(st.s.traces[cp.RunID], &cp)
	return nil
}

func (st *traceSink) ListByRun(_ context.Context, runID string) ([]*store.TraceRecord, error) {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	src := st.s.traces[runID]
	out := make([]*store.TraceRecord, 0, len(src))
	for _, t := range src {
		cp := *t
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Step != out[j].Step {
			return out[i].Step < out[j].Step
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}
