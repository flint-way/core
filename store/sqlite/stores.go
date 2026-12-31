package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/flint-way/core/store"
	"github.com/flint-way/core/types"
)

// --- SessionStore ---

type sessionStore struct{ s *Store }

func (st *sessionStore) Create(ctx context.Context, rec *store.SessionRecord) error {
	now := time.Now().UTC()
	created := rec.CreatedAt
	if created.IsZero() {
		created = now
	}
	updated := rec.UpdatedAt
	if updated.IsZero() {
		updated = created
	}
	_, err := st.s.db.ExecContext(ctx,
		`INSERT INTO sessions (id, title, work_dir, model, summary, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   title=excluded.title, work_dir=excluded.work_dir, model=excluded.model,
		   summary=excluded.summary, updated_at=excluded.updated_at`,
		rec.ID, rec.Title, rec.WorkDir, rec.Model, rec.Summary, formatTime(created), formatTime(updated),
	)
	return err
}

func (st *sessionStore) Get(ctx context.Context, id string) (*store.SessionRecord, error) {
	var rec store.SessionRecord
	var cAt, uAt string
	err := st.s.db.QueryRowContext(ctx,
		`SELECT id, title, work_dir, model, summary, created_at, updated_at FROM sessions WHERE id = ?`, id,
	).Scan(&rec.ID, &rec.Title, &rec.WorkDir, &rec.Model, &rec.Summary, &cAt, &uAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rec.CreatedAt = parseTime(cAt)
	rec.UpdatedAt = parseTime(uAt)
	return &rec, nil
}

func (st *sessionStore) List(ctx context.Context, limit int) ([]*store.SessionRecord, error) {
	q := `SELECT id, title, work_dir, model, summary, created_at, updated_at FROM sessions ORDER BY updated_at DESC`
	var args []any
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := st.s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*store.SessionRecord
	for rows.Next() {
		var rec store.SessionRecord
		var cAt, uAt string
		if err := rows.Scan(&rec.ID, &rec.Title, &rec.WorkDir, &rec.Model, &rec.Summary, &cAt, &uAt); err != nil {
			return nil, err
		}
		rec.CreatedAt = parseTime(cAt)
		rec.UpdatedAt = parseTime(uAt)
		out = append(out, &rec)
	}
	return out, rows.Err()
}

func (st *sessionStore) Delete(ctx context.Context, id string) error {
	res, err := st.s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (st *sessionStore) AppendMessage(ctx context.Context, msg *store.MessageRecord) error {
	attJSON, _ := json.Marshal(msg.Attachments)
	tcJSON, _ := json.Marshal(msg.ToolCalls)
	created := msg.CreatedAt
	if created.IsZero() {
		created = time.Now().UTC()
	}
	tx, err := st.s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, msg.SessionID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return store.ErrNotFound
	} else if err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO messages (id, session_id, seq, role, content, reasoning, attachments_json, tool_calls_json, tool_call_id, token_count, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		msg.ID, msg.SessionID, msg.Seq, msg.Role, msg.Message, msg.Reasoning, string(attJSON), string(tcJSON), msg.ToolCallID, msg.TokenCount, formatTime(created),
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ? WHERE id = ?`, formatTime(created), msg.SessionID); err != nil {
		return err
	}
	return tx.Commit()
}

func (st *sessionStore) ReplaceMessages(ctx context.Context, sessionID string, msgs []*store.MessageRecord) error {
	now := time.Now().UTC()
	tx, err := st.s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, sessionID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return store.ErrNotFound
	} else if err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE session_id = ?`, sessionID); err != nil {
		return err
	}
	for i, m := range msgs {
		seq := m.Seq
		if seq == 0 {
			seq = i + 1
		}
		cAt := m.CreatedAt
		if cAt.IsZero() {
			cAt = now
		}
		id := m.ID
		if id == "" {
			id = fmt.Sprintf("%s-msg-%d", sessionID, seq)
		}
		attJSON, _ := json.Marshal(m.Attachments)
		tcJSON, _ := json.Marshal(m.ToolCalls)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO messages (id, session_id, seq, role, content, reasoning, attachments_json, tool_calls_json, tool_call_id, token_count, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, sessionID, seq, m.Role, m.Message, m.Reasoning, string(attJSON), string(tcJSON), m.ToolCallID, m.TokenCount, formatTime(cAt),
		); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ? WHERE id = ?`, formatTime(now), sessionID); err != nil {
		return err
	}
	return tx.Commit()
}

func (st *sessionStore) GetMessages(ctx context.Context, sessionID string) ([]*store.MessageRecord, error) {
	var exists int
	if err := st.s.db.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, sessionID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	} else if err != nil {
		return nil, err
	}
	rows, err := st.s.db.QueryContext(ctx,
		`SELECT id, session_id, seq, role, content, reasoning, attachments_json, tool_calls_json, tool_call_id, token_count, created_at
		 FROM messages WHERE session_id = ? ORDER BY seq ASC`, sessionID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*store.MessageRecord
	for rows.Next() {
		var rec store.MessageRecord
		var attJSON, tcJSON, cAt string
		if err := rows.Scan(&rec.ID, &rec.SessionID, &rec.Seq, &rec.Role, &rec.Message, &rec.Reasoning, &attJSON, &tcJSON, &rec.ToolCallID, &rec.TokenCount, &cAt); err != nil {
			return nil, err
		}
		if attJSON != "" && attJSON != "[]" {
			_ = json.Unmarshal([]byte(attJSON), &rec.Attachments)
		}
		if tcJSON != "" && tcJSON != "[]" {
			_ = json.Unmarshal([]byte(tcJSON), &rec.ToolCalls)
		}
		rec.CreatedAt = parseTime(cAt)
		out = append(out, &rec)
	}
	return out, rows.Err()
}

func (st *sessionStore) SetSummary(ctx context.Context, sessionID string, summary string) error {
	res, err := st.s.db.ExecContext(ctx, `UPDATE sessions SET summary = ?, updated_at = ? WHERE id = ?`, summary, formatTime(time.Now().UTC()), sessionID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// --- RunStore ---

type runStore struct{ s *Store }

func (st *runStore) Create(ctx context.Context, run *store.RunRecord) error {
	now := time.Now().UTC()
	created := run.CreatedAt
	if created.IsZero() {
		created = now
	}
	updated := run.UpdatedAt
	if updated.IsZero() {
		updated = created
	}
	lease := ""
	if run.LeaseUntil != nil {
		lease = formatTime(*run.LeaseUntil)
	}
	_, err := st.s.db.ExecContext(ctx,
		`INSERT INTO runs (id, session_id, parent_run_id, status, step_index, pending_tool_json, queued_inputs_json, dryrun_snapshot_json, budget_used_json, lease_until, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		run.ID, run.SessionID, run.ParentRunID, string(run.Status), run.StepIndex,
		run.PendingToolJSON, run.QueuedInputsJSON, run.DryRunSnapshotJSON, run.BudgetUsedJSON,
		lease, formatTime(created), formatTime(updated),
	)
	return err
}

func (st *runStore) Get(ctx context.Context, id string) (*store.RunRecord, error) {
	return st.scanRun(st.s.db.QueryRowContext(ctx,
		`SELECT id, session_id, parent_run_id, status, step_index, pending_tool_json, queued_inputs_json, dryrun_snapshot_json, budget_used_json, lease_until, created_at, updated_at
		 FROM runs WHERE id = ?`, id))
}

func (st *runStore) scanRun(row interface{ Scan(dest ...any) error }) (*store.RunRecord, error) {
	var rec store.RunRecord
	var status, lease, cAt, uAt string
	err := row.Scan(&rec.ID, &rec.SessionID, &rec.ParentRunID, &status, &rec.StepIndex,
		&rec.PendingToolJSON, &rec.QueuedInputsJSON, &rec.DryRunSnapshotJSON, &rec.BudgetUsedJSON,
		&lease, &cAt, &uAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rec.Status = store.RunStatus(status)
	if lease != "" {
		t := parseTime(lease)
		rec.LeaseUntil = &t
	}
	rec.CreatedAt = parseTime(cAt)
	rec.UpdatedAt = parseTime(uAt)
	return &rec, nil
}

func (st *runStore) Update(ctx context.Context, run *store.RunRecord) error {
	lease := ""
	if run.LeaseUntil != nil {
		lease = formatTime(*run.LeaseUntil)
	}
	res, err := st.s.db.ExecContext(ctx,
		`UPDATE runs SET status = ?, step_index = ?, pending_tool_json = ?, queued_inputs_json = ?, dryrun_snapshot_json = ?, budget_used_json = ?, lease_until = ?, updated_at = ?
		 WHERE id = ?`,
		string(run.Status), run.StepIndex, run.PendingToolJSON, run.QueuedInputsJSON, run.DryRunSnapshotJSON, run.BudgetUsedJSON, lease, formatTime(time.Now().UTC()), run.ID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (st *runStore) ListBySession(ctx context.Context, sessionID string) ([]*store.RunRecord, error) {
	rows, err := st.s.db.QueryContext(ctx,
		`SELECT id, session_id, parent_run_id, status, step_index, pending_tool_json, queued_inputs_json, dryrun_snapshot_json, budget_used_json, lease_until, created_at, updated_at
		 FROM runs WHERE session_id = ? ORDER BY created_at DESC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*store.RunRecord
	for rows.Next() {
		r, err := st.scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (st *runStore) ListByStatus(ctx context.Context, status store.RunStatus, limit int) ([]*store.RunRecord, error) {
	q := `SELECT id, session_id, parent_run_id, status, step_index, pending_tool_json, queued_inputs_json, dryrun_snapshot_json, budget_used_json, lease_until, created_at, updated_at
		  FROM runs WHERE status = ? ORDER BY updated_at ASC`
	args := []any{string(status)}
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := st.s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*store.RunRecord
	for rows.Next() {
		r, err := st.scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// --- MilestoneStore ---

type milestoneStore struct{ s *Store }

func (st *milestoneStore) Save(ctx context.Context, m *store.MilestoneRecord) error {
	preJSON, _ := json.Marshal(m.Preconditions)
	exitJSON, _ := json.Marshal(m.ExitCriteria)
	_, err := st.s.db.ExecContext(ctx,
		`INSERT INTO milestones (id, run_id, seq, title, goal, preconditions_json, exit_criteria_json, max_steps, max_cost_usd, status, handoff_json, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   seq=excluded.seq, title=excluded.title, goal=excluded.goal, preconditions_json=excluded.preconditions_json,
		   exit_criteria_json=excluded.exit_criteria_json, max_steps=excluded.max_steps, max_cost_usd=excluded.max_cost_usd,
		   status=excluded.status, handoff_json=excluded.handoff_json, updated_at=excluded.updated_at`,
		m.ID, m.RunID, m.Seq, m.Title, m.Goal, string(preJSON), string(exitJSON), m.MaxSteps, m.MaxCostUSD, string(m.Status), m.HandoffJSON, formatTime(time.Now().UTC()),
	)
	return err
}

func (st *milestoneStore) ListByRun(ctx context.Context, runID string) ([]*store.MilestoneRecord, error) {
	rows, err := st.s.db.QueryContext(ctx,
		`SELECT id, run_id, seq, title, goal, preconditions_json, exit_criteria_json, max_steps, max_cost_usd, status, handoff_json, updated_at
		 FROM milestones WHERE run_id = ? ORDER BY seq ASC`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*store.MilestoneRecord
	for rows.Next() {
		var m store.MilestoneRecord
		var preJSON, exitJSON, status, uAt string
		if err := rows.Scan(&m.ID, &m.RunID, &m.Seq, &m.Title, &m.Goal, &preJSON, &exitJSON, &m.MaxSteps, &m.MaxCostUSD, &status, &m.HandoffJSON, &uAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(preJSON), &m.Preconditions)
		_ = json.Unmarshal([]byte(exitJSON), &m.ExitCriteria)
		m.Status = store.MilestoneStatus(status)
		m.UpdatedAt = parseTime(uAt)
		out = append(out, &m)
	}
	return out, rows.Err()
}

func (st *milestoneStore) UpdateStatus(ctx context.Context, id string, status store.MilestoneStatus, handoffJSON string) error {
	res, err := st.s.db.ExecContext(ctx,
		`UPDATE milestones SET status = ?, handoff_json = ?, updated_at = ? WHERE id = ?`,
		string(status), handoffJSON, formatTime(time.Now().UTC()), id,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// --- CheckpointStore ---

type checkpointStore struct{ s *Store }

func (st *checkpointStore) Save(ctx context.Context, cp *store.CheckpointRecord) error {
	cAt := cp.CreatedAt
	if cAt.IsZero() {
		cAt = time.Now().UTC()
	}
	_, err := st.s.db.ExecContext(ctx,
		`INSERT INTO checkpoints (id, session_id, run_id, label, msg_seq, metrics_json, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET label=excluded.label, msg_seq=excluded.msg_seq, metrics_json=excluded.metrics_json`,
		cp.ID, cp.SessionID, cp.RunID, cp.Label, cp.MsgSeq, cp.MetricsJSON, formatTime(cAt),
	)
	return err
}

func (st *checkpointStore) Get(ctx context.Context, id string) (*store.CheckpointRecord, error) {
	var cp store.CheckpointRecord
	var cAt string
	err := st.s.db.QueryRowContext(ctx,
		`SELECT id, session_id, run_id, label, msg_seq, metrics_json, created_at FROM checkpoints WHERE id = ?`, id,
	).Scan(&cp.ID, &cp.SessionID, &cp.RunID, &cp.Label, &cp.MsgSeq, &cp.MetricsJSON, &cAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	cp.CreatedAt = parseTime(cAt)
	return &cp, nil
}

func (st *checkpointStore) ListBySession(ctx context.Context, sessionID string) ([]*store.CheckpointRecord, error) {
	rows, err := st.s.db.QueryContext(ctx,
		`SELECT id, session_id, run_id, label, msg_seq, metrics_json, created_at FROM checkpoints WHERE session_id = ? ORDER BY created_at ASC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*store.CheckpointRecord
	for rows.Next() {
		var cp store.CheckpointRecord
		var cAt string
		if err := rows.Scan(&cp.ID, &cp.SessionID, &cp.RunID, &cp.Label, &cp.MsgSeq, &cp.MetricsJSON, &cAt); err != nil {
			return nil, err
		}
		cp.CreatedAt = parseTime(cAt)
		out = append(out, &cp)
	}
	return out, rows.Err()
}

func (st *checkpointStore) Delete(ctx context.Context, id string) error {
	res, err := st.s.db.ExecContext(ctx, `DELETE FROM checkpoints WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// --- ExperienceStore (with FTS5) ---

type experienceStore struct{ s *Store }

func (st *experienceStore) Save(ctx context.Context, exp *store.ExperienceRecord) error {
	now := time.Now().UTC()
	cAt := exp.CreatedAt
	if cAt.IsZero() {
		cAt = now
	}
	status := exp.Status
	if status == "" {
		status = store.ExperienceStatusDraft
	}
	tagsJSON, _ := json.Marshal(exp.Tags)
	tagsText := strings.Join(exp.Tags, " ")
	expAt := ""
	if exp.ExpiresAt != nil {
		expAt = formatTime(*exp.ExpiresAt)
	}

	tx, err := st.s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO experiences (id, scope, category, status, title, content, tags_json, tags_text, source_trace_id, hit_count, fail_count, expires_at, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   scope=excluded.scope, category=excluded.category, status=excluded.status,
		   title=excluded.title, content=excluded.content, tags_json=excluded.tags_json, tags_text=excluded.tags_text,
		   source_trace_id=excluded.source_trace_id, hit_count=excluded.hit_count, fail_count=excluded.fail_count,
		   expires_at=excluded.expires_at, updated_at=excluded.updated_at`,
		exp.ID, exp.Scope, exp.Category, string(status), exp.Title, exp.Content, string(tagsJSON), tagsText,
		exp.SourceTraceID, exp.HitCount, exp.FailCount, expAt, formatTime(cAt), formatTime(now),
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM experiences_fts WHERE id = ?`, exp.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO experiences_fts (id, title, content, tags_text) VALUES (?, ?, ?, ?)`, exp.ID, exp.Title, exp.Content, tagsText); err != nil {
		return err
	}
	return tx.Commit()
}

func (st *experienceStore) scanExp(row interface{ Scan(dest ...any) error }) (*store.ExperienceRecord, error) {
	var rec store.ExperienceRecord
	var status, tagsJSON, expAt, cAt, uAt string
	err := row.Scan(&rec.ID, &rec.Scope, &rec.Category, &status, &rec.Title, &rec.Content, &tagsJSON, &rec.SourceTraceID, &rec.HitCount, &rec.FailCount, &expAt, &cAt, &uAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rec.Status = store.ExperienceStatus(status)
	_ = json.Unmarshal([]byte(tagsJSON), &rec.Tags)
	if expAt != "" {
		t := parseTime(expAt)
		rec.ExpiresAt = &t
	}
	rec.CreatedAt = parseTime(cAt)
	rec.UpdatedAt = parseTime(uAt)
	return &rec, nil
}

func (st *experienceStore) Get(ctx context.Context, id string) (*store.ExperienceRecord, error) {
	return st.scanExp(st.s.db.QueryRowContext(ctx,
		`SELECT id, scope, category, status, title, content, tags_json, source_trace_id, hit_count, fail_count, expires_at, created_at, updated_at
		 FROM experiences WHERE id = ?`, id))
}

func (st *experienceStore) List(ctx context.Context, scope string, status store.ExperienceStatus) ([]*store.ExperienceRecord, error) {
	q := `SELECT id, scope, category, status, title, content, tags_json, source_trace_id, hit_count, fail_count, expires_at, created_at, updated_at FROM experiences WHERE 1=1`
	var args []any
	if scope != "" {
		q += ` AND scope = ?`
		args = append(args, scope)
	}
	if status != "" {
		q += ` AND status = ?`
		args = append(args, string(status))
	}
	q += ` ORDER BY updated_at DESC`
	rows, err := st.s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*store.ExperienceRecord
	for rows.Next() {
		r, err := st.scanExp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (st *experienceStore) Search(ctx context.Context, query string, scope string, status store.ExperienceStatus, limit int) ([]*store.ExperienceRecord, error) {
	ftsQ := buildFTSQuery(query)
	var q string
	var args []any
	if ftsQ != "" {
		q = `SELECT e.id, e.scope, e.category, e.status, e.title, e.content, e.tags_json, e.source_trace_id, e.hit_count, e.fail_count, e.expires_at, e.created_at, e.updated_at
		     FROM experiences e JOIN experiences_fts f ON e.id = f.id
		     WHERE experiences_fts MATCH ?`
		args = append(args, ftsQ)
	} else {
		q = `SELECT id, scope, category, status, title, content, tags_json, source_trace_id, hit_count, fail_count, expires_at, created_at, updated_at
		     FROM experiences WHERE 1=1`
	}
	if scope != "" {
		q += ` AND scope = ?`
		args = append(args, scope)
	}
	if status != "" {
		q += ` AND status = ?`
		args = append(args, string(status))
	}
	q += ` ORDER BY hit_count DESC, updated_at DESC`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := st.s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*store.ExperienceRecord
	for rows.Next() {
		r, err := st.scanExp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (st *experienceStore) UpdateStatus(ctx context.Context, id string, status store.ExperienceStatus) error {
	res, err := st.s.db.ExecContext(ctx, `UPDATE experiences SET status = ?, updated_at = ? WHERE id = ?`, string(status), formatTime(time.Now().UTC()), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (st *experienceStore) RecordFeedback(ctx context.Context, id string, success bool) error {
	col := "fail_count"
	if success {
		col = "hit_count"
	}
	res, err := st.s.db.ExecContext(ctx, fmt.Sprintf(`UPDATE experiences SET %s = %s + 1, updated_at = ? WHERE id = ?`, col, col), formatTime(time.Now().UTC()), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (st *experienceStore) Delete(ctx context.Context, id string) error {
	tx, err := st.s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM experiences WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM experiences_fts WHERE id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// --- 懒建表守卫（P3）---
// 写路径 ensure 建表；读/更新路径表不存在时按空/未找到
// 返回，绝不因一次查询把空表建回来。

func (s *Store) ensureLazyTable(ctx context.Context, ddl string) error {
	_, err := s.db.ExecContext(ctx, ddl)
	return err
}

func (s *Store) lazyTableExists(ctx context.Context, table string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&n)
	return n > 0, err
}

// --- TaskBoardStore ---

type taskBoardStore struct{ s *Store }

func (st *taskBoardStore) CreateTask(ctx context.Context, task *store.BoardTaskRecord) error {
	if err := st.s.ensureLazyTable(ctx, taskBoardDDL); err != nil {
		return err
	}
	now := time.Now().UTC()
	cAt := task.CreatedAt
	if cAt.IsZero() {
		cAt = now
	}
	status := task.Status
	if status == "" {
		status = store.BoardTaskStatusOpen
	}
	ver := task.Version
	if ver == 0 {
		ver = 1
	}
	depsJSON, _ := json.Marshal(task.Deps)
	_, err := st.s.db.ExecContext(ctx,
		`INSERT INTO task_board (id, root_run_id, title, description, status, owner_agent_id, deps_json, artifact, version, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		task.ID, task.RootRunID, task.Title, task.Description, string(status), task.OwnerAgentID, string(depsJSON), task.Artifact, ver, formatTime(cAt), formatTime(now),
	)
	return err
}

func (st *taskBoardStore) GetTask(ctx context.Context, id string) (*store.BoardTaskRecord, error) {
	if ok, err := st.s.lazyTableExists(ctx, "task_board"); err != nil || !ok {
		if err != nil {
			return nil, err
		}
		return nil, store.ErrNotFound
	}
	var t store.BoardTaskRecord
	var status, depsJSON, cAt, uAt string
	err := st.s.db.QueryRowContext(ctx,
		`SELECT id, root_run_id, title, description, status, owner_agent_id, deps_json, artifact, version, created_at, updated_at FROM task_board WHERE id = ?`, id,
	).Scan(&t.ID, &t.RootRunID, &t.Title, &t.Description, &status, &t.OwnerAgentID, &depsJSON, &t.Artifact, &t.Version, &cAt, &uAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	t.Status = store.BoardTaskStatus(status)
	_ = json.Unmarshal([]byte(depsJSON), &t.Deps)
	t.CreatedAt = parseTime(cAt)
	t.UpdatedAt = parseTime(uAt)
	return &t, nil
}

func (st *taskBoardStore) ListTasks(ctx context.Context, rootRunID string) ([]*store.BoardTaskRecord, error) {
	if ok, err := st.s.lazyTableExists(ctx, "task_board"); err != nil || !ok {
		return nil, err
	}
	rows, err := st.s.db.QueryContext(ctx,
		`SELECT id, root_run_id, title, description, status, owner_agent_id, deps_json, artifact, version, created_at, updated_at
		 FROM task_board WHERE root_run_id = ? ORDER BY created_at ASC`, rootRunID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*store.BoardTaskRecord
	for rows.Next() {
		var t store.BoardTaskRecord
		var status, depsJSON, cAt, uAt string
		if err := rows.Scan(&t.ID, &t.RootRunID, &t.Title, &t.Description, &status, &t.OwnerAgentID, &depsJSON, &t.Artifact, &t.Version, &cAt, &uAt); err != nil {
			return nil, err
		}
		t.Status = store.BoardTaskStatus(status)
		_ = json.Unmarshal([]byte(depsJSON), &t.Deps)
		t.CreatedAt = parseTime(cAt)
		t.UpdatedAt = parseTime(uAt)
		out = append(out, &t)
	}
	return out, rows.Err()
}

func (st *taskBoardStore) ClaimTask(ctx context.Context, taskID, ownerAgentID string, expectedVersion int64) error {
	if ok, err := st.s.lazyTableExists(ctx, "task_board"); err != nil || !ok {
		if err != nil {
			return err
		}
		return store.ErrNotFound
	}
	res, err := st.s.db.ExecContext(ctx,
		`UPDATE task_board SET owner_agent_id = ?, status = ?, version = version + 1, updated_at = ?
		 WHERE id = ? AND version = ? AND (status = ? OR owner_agent_id = ?)`,
		ownerAgentID, string(store.BoardTaskStatusClaimed), formatTime(time.Now().UTC()),
		taskID, expectedVersion, string(store.BoardTaskStatusOpen), ownerAgentID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		return nil
	}
	var exists int
	if err := st.s.db.QueryRowContext(ctx, `SELECT 1 FROM task_board WHERE id = ?`, taskID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return store.ErrNotFound
	}
	return store.ErrConflict
}

func (st *taskBoardStore) UpdateStatus(ctx context.Context, taskID string, status store.BoardTaskStatus, artifact string) error {
	if ok, err := st.s.lazyTableExists(ctx, "task_board"); err != nil || !ok {
		if err != nil {
			return err
		}
		return store.ErrNotFound
	}
	res, err := st.s.db.ExecContext(ctx,
		`UPDATE task_board SET status = ?, artifact = CASE WHEN ? != '' THEN ? ELSE artifact END, version = version + 1, updated_at = ? WHERE id = ?`,
		string(status), artifact, artifact, formatTime(time.Now().UTC()), taskID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// --- MailboxStore ---

type mailboxStore struct{ s *Store }

func (st *mailboxStore) Send(ctx context.Context, msg *store.AgentMessageRecord) error {
	cAt := msg.CreatedAt
	if cAt.IsZero() {
		cAt = time.Now().UTC()
	}
	_, err := st.s.db.ExecContext(ctx,
		`INSERT INTO agent_messages (id, root_run_id, from_agent, to_agent, kind, payload, acked_at, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, '', ?)`,
		msg.ID, msg.RootRunID, msg.FromAgent, msg.ToAgent, msg.Kind, msg.Payload, formatTime(cAt),
	)
	return err
}

func (st *mailboxStore) ListPending(ctx context.Context, toAgent string, limit int) ([]*store.AgentMessageRecord, error) {
	q := `SELECT id, root_run_id, from_agent, to_agent, kind, payload, created_at
		  FROM agent_messages WHERE to_agent = ? AND acked_at = '' ORDER BY created_at ASC`
	args := []any{toAgent}
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := st.s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*store.AgentMessageRecord
	for rows.Next() {
		var m store.AgentMessageRecord
		var cAt string
		if err := rows.Scan(&m.ID, &m.RootRunID, &m.FromAgent, &m.ToAgent, &m.Kind, &m.Payload, &cAt); err != nil {
			return nil, err
		}
		m.CreatedAt = parseTime(cAt)
		out = append(out, &m)
	}
	return out, rows.Err()
}

func (st *mailboxStore) Ack(ctx context.Context, messageID string) error {
	res, err := st.s.db.ExecContext(ctx, `UPDATE agent_messages SET acked_at = ? WHERE id = ?`, formatTime(time.Now().UTC()), messageID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// --- EvalStore ---

type evalStore struct{ s *Store }

func (st *evalStore) SaveRun(ctx context.Context, run *store.EvalRunRecord) error {
	if err := st.s.ensureLazyTable(ctx, evalDDL); err != nil {
		return err
	}
	cAt := run.CreatedAt
	if cAt.IsZero() {
		cAt = time.Now().UTC()
	}
	_, err := st.s.db.ExecContext(ctx,
		`INSERT INTO eval_runs (id, suite_id, pass_rate, total_tokens, total_cost_usd, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		run.ID, run.SuiteID, run.PassRate, run.TotalTokens, run.TotalCostUSD, formatTime(cAt),
	)
	return err
}

func (st *evalStore) SaveResult(ctx context.Context, res *store.EvalResultRecord) error {
	if err := st.s.ensureLazyTable(ctx, evalDDL); err != nil {
		return err
	}
	cAt := res.CreatedAt
	if cAt.IsZero() {
		cAt = time.Now().UTC()
	}
	passed := 0
	if res.Passed {
		passed = 1
	}
	_, err := st.s.db.ExecContext(ctx,
		`INSERT INTO eval_results (id, eval_run_id, case_id, passed, summary, details_json, tokens, cost_usd, replay_id, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		res.ID, res.EvalRunID, res.CaseID, passed, res.Summary, res.DetailsJSON, res.Tokens, res.CostUSD, res.ReplayID, formatTime(cAt),
	)
	return err
}

func (st *evalStore) GetRun(ctx context.Context, id string) (*store.EvalRunRecord, error) {
	if ok, err := st.s.lazyTableExists(ctx, "eval_runs"); err != nil || !ok {
		if err != nil {
			return nil, err
		}
		return nil, store.ErrNotFound
	}
	var r store.EvalRunRecord
	var cAt string
	err := st.s.db.QueryRowContext(ctx,
		`SELECT id, suite_id, pass_rate, total_tokens, total_cost_usd, created_at FROM eval_runs WHERE id = ?`, id,
	).Scan(&r.ID, &r.SuiteID, &r.PassRate, &r.TotalTokens, &r.TotalCostUSD, &cAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	r.CreatedAt = parseTime(cAt)
	return &r, nil
}

func (st *evalStore) ListRuns(ctx context.Context, suiteID string, limit int) ([]*store.EvalRunRecord, error) {
	if ok, err := st.s.lazyTableExists(ctx, "eval_runs"); err != nil || !ok {
		return nil, err
	}
	q := `SELECT id, suite_id, pass_rate, total_tokens, total_cost_usd, created_at FROM eval_runs WHERE 1=1`
	var args []any
	if suiteID != "" {
		q += ` AND suite_id = ?`
		args = append(args, suiteID)
	}
	q += ` ORDER BY created_at DESC`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := st.s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*store.EvalRunRecord
	for rows.Next() {
		var r store.EvalRunRecord
		var cAt string
		if err := rows.Scan(&r.ID, &r.SuiteID, &r.PassRate, &r.TotalTokens, &r.TotalCostUSD, &cAt); err != nil {
			return nil, err
		}
		r.CreatedAt = parseTime(cAt)
		out = append(out, &r)
	}
	return out, rows.Err()
}

func (st *evalStore) ListResults(ctx context.Context, evalRunID string) ([]*store.EvalResultRecord, error) {
	if ok, err := st.s.lazyTableExists(ctx, "eval_results"); err != nil || !ok {
		return nil, err
	}
	rows, err := st.s.db.QueryContext(ctx,
		`SELECT id, eval_run_id, case_id, passed, summary, details_json, tokens, cost_usd, replay_id, created_at
		 FROM eval_results WHERE eval_run_id = ? ORDER BY created_at ASC`, evalRunID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*store.EvalResultRecord
	for rows.Next() {
		var r store.EvalResultRecord
		var passed int
		var cAt string
		if err := rows.Scan(&r.ID, &r.EvalRunID, &r.CaseID, &passed, &r.Summary, &r.DetailsJSON, &r.Tokens, &r.CostUSD, &r.ReplayID, &cAt); err != nil {
			return nil, err
		}
		r.Passed = passed == 1
		r.CreatedAt = parseTime(cAt)
		out = append(out, &r)
	}
	return out, rows.Err()
}

// --- AuditSink (with FTS5 + optional JSONL) ---

type auditSink struct{ s *Store }

func (st *auditSink) Write(ctx context.Context, rec *store.AuditRecord) error {
	cAt := rec.CreatedAt
	if cAt.IsZero() {
		cAt = time.Now().UTC()
	}
	tx, err := st.s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO audit_logs (id, run_id, agent_id, tool_name, risk_tier, decision, args_masked, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.ID, rec.RunID, rec.AgentID, rec.ToolName, rec.RiskTier, rec.Decision, rec.ArgsMasked, formatTime(cAt),
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO audit_logs_fts (id, tool_name, decision, args_masked) VALUES (?, ?, ?, ?)`,
		rec.ID, rec.ToolName, rec.Decision, rec.ArgsMasked,
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if st.s.opts.auditJSONLPath != "" {
		return st.s.appendJSONL(st.s.opts.auditJSONLPath, rec)
	}
	return nil
}

func (st *auditSink) Query(ctx context.Context, q store.AuditQuery) ([]*store.AuditRecord, error) {
	ftsQ := buildFTSQuery(q.Keyword)
	var sqlStr string
	var args []any
	if ftsQ != "" {
		sqlStr = `SELECT a.id, a.run_id, a.agent_id, a.tool_name, a.risk_tier, a.decision, a.args_masked, a.created_at
		          FROM audit_logs a JOIN audit_logs_fts f ON a.id = f.id
		          WHERE audit_logs_fts MATCH ?`
		args = append(args, ftsQ)
	} else {
		sqlStr = `SELECT id, run_id, agent_id, tool_name, risk_tier, decision, args_masked, created_at FROM audit_logs WHERE 1=1`
	}
	if q.RunID != "" {
		sqlStr += ` AND run_id = ?`
		args = append(args, q.RunID)
	}
	if q.ToolName != "" {
		sqlStr += ` AND tool_name = ?`
		args = append(args, q.ToolName)
	}
	sqlStr += ` ORDER BY created_at DESC`
	if q.Limit > 0 {
		sqlStr += ` LIMIT ?`
		args = append(args, q.Limit)
	}
	rows, err := st.s.db.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*store.AuditRecord
	for rows.Next() {
		var r store.AuditRecord
		var cAt string
		if err := rows.Scan(&r.ID, &r.RunID, &r.AgentID, &r.ToolName, &r.RiskTier, &r.Decision, &r.ArgsMasked, &cAt); err != nil {
			return nil, err
		}
		r.CreatedAt = parseTime(cAt)
		out = append(out, &r)
	}
	return out, rows.Err()
}

// --- TraceSink (with optional JSONL) ---

type traceSink struct{ s *Store }

func (st *traceSink) Write(ctx context.Context, rec *store.TraceRecord) error {
	cAt := rec.CreatedAt
	if cAt.IsZero() {
		cAt = time.Now().UTC()
	}
	if _, err := st.s.db.ExecContext(ctx,
		`INSERT INTO traces (id, run_id, step, event_type, payload_json, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		rec.ID, rec.RunID, rec.Step, rec.EventType, rec.PayloadJSON, formatTime(cAt),
	); err != nil {
		return err
	}
	if st.s.opts.traceJSONLDir != "" && rec.RunID != "" {
		safeID := strings.ReplaceAll(rec.RunID, "..", "_")
		path := filepath.Join(st.s.opts.traceJSONLDir, safeID+".jsonl")
		return st.s.appendJSONL(path, rec)
	}
	return nil
}

func (st *traceSink) ListByRun(ctx context.Context, runID string) ([]*store.TraceRecord, error) {
	rows, err := st.s.db.QueryContext(ctx,
		`SELECT id, run_id, step, event_type, payload_json, created_at FROM traces WHERE run_id = ? ORDER BY step ASC, created_at ASC`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*store.TraceRecord
	for rows.Next() {
		var r store.TraceRecord
		var cAt string
		if err := rows.Scan(&r.ID, &r.RunID, &r.Step, &r.EventType, &r.PayloadJSON, &cAt); err != nil {
			return nil, err
		}
		r.CreatedAt = parseTime(cAt)
		out = append(out, &r)
	}
	return out, rows.Err()
}

var _ types.Attachment
