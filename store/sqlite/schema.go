package sqlite

// schemaDDL 只含 core 运行态表（见 store.RuntimeTables）；
// 业务表在 app assistant.db，可选表懒建（见文件尾）。
const schemaDDL = `
CREATE TABLE IF NOT EXISTS sessions (
	id TEXT PRIMARY KEY,
	title TEXT NOT NULL DEFAULT '',
	work_dir TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	summary TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sessions_updated ON sessions(updated_at DESC);

CREATE TABLE IF NOT EXISTS messages (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	role TEXT NOT NULL,
	content TEXT NOT NULL DEFAULT '',
	reasoning TEXT NOT NULL DEFAULT '',
	attachments_json TEXT NOT NULL DEFAULT '[]',
	tool_calls_json TEXT NOT NULL DEFAULT '[]',
	tool_call_id TEXT NOT NULL DEFAULT '',
	token_count INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	FOREIGN KEY(session_id) REFERENCES sessions(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_messages_session_seq ON messages(session_id, seq);

CREATE TABLE IF NOT EXISTS runs (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	parent_run_id TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	step_index INTEGER NOT NULL DEFAULT 0,
	pending_tool_json TEXT NOT NULL DEFAULT '',
	queued_inputs_json TEXT NOT NULL DEFAULT '',
	dryrun_snapshot_json TEXT NOT NULL DEFAULT '',
	budget_used_json TEXT NOT NULL DEFAULT '',
	lease_until TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_runs_session ON runs(session_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_runs_status ON runs(status, updated_at ASC);

CREATE TABLE IF NOT EXISTS milestones (
	id TEXT PRIMARY KEY,
	run_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	title TEXT NOT NULL,
	goal TEXT NOT NULL DEFAULT '',
	preconditions_json TEXT NOT NULL DEFAULT '[]',
	exit_criteria_json TEXT NOT NULL DEFAULT '[]',
	max_steps INTEGER NOT NULL DEFAULT 0,
	max_cost_usd REAL NOT NULL DEFAULT 0,
	status TEXT NOT NULL,
	handoff_json TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_milestones_run_seq ON milestones(run_id, seq);

CREATE TABLE IF NOT EXISTS checkpoints (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	run_id TEXT NOT NULL DEFAULT '',
	label TEXT NOT NULL DEFAULT '',
	msg_seq INTEGER NOT NULL DEFAULT 0,
	metrics_json TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_checkpoints_session ON checkpoints(session_id, created_at ASC);

CREATE TABLE IF NOT EXISTS experiences (
	id TEXT PRIMARY KEY,
	scope TEXT NOT NULL,
	category TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	title TEXT NOT NULL,
	content TEXT NOT NULL,
	tags_json TEXT NOT NULL DEFAULT '[]',
	tags_text TEXT NOT NULL DEFAULT '',
	source_trace_id TEXT NOT NULL DEFAULT '',
	hit_count INTEGER NOT NULL DEFAULT 0,
	fail_count INTEGER NOT NULL DEFAULT 0,
	expires_at TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_experiences_scope_status ON experiences(scope, status);

CREATE VIRTUAL TABLE IF NOT EXISTS experiences_fts USING fts5(
	id UNINDEXED,
	title,
	content,
	tags_text
);

CREATE TABLE IF NOT EXISTS agent_messages (
	id TEXT PRIMARY KEY,
	root_run_id TEXT NOT NULL,
	from_agent TEXT NOT NULL,
	to_agent TEXT NOT NULL,
	kind TEXT NOT NULL DEFAULT '',
	payload TEXT NOT NULL DEFAULT '',
	acked_at TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_agent_messages_to ON agent_messages(to_agent, acked_at, created_at ASC);

CREATE TABLE IF NOT EXISTS audit_logs (
	id TEXT PRIMARY KEY,
	run_id TEXT NOT NULL DEFAULT '',
	agent_id TEXT NOT NULL DEFAULT '',
	tool_name TEXT NOT NULL,
	risk_tier TEXT NOT NULL,
	decision TEXT NOT NULL,
	args_masked TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_audit_logs_run ON audit_logs(run_id, created_at DESC);

CREATE VIRTUAL TABLE IF NOT EXISTS audit_logs_fts USING fts5(
	id UNINDEXED,
	tool_name,
	decision,
	args_masked
);

CREATE TABLE IF NOT EXISTS traces (
	id TEXT PRIMARY KEY,
	run_id TEXT NOT NULL,
	step INTEGER NOT NULL DEFAULT 0,
	event_type TEXT NOT NULL,
	payload_json TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_traces_run_step ON traces(run_id, step ASC, created_at ASC);

-- TurnViewSnapshot：presenter 语义投影快照。引用制——
-- snapshot_json 只存状态枚举 + 引用 ID/截断预览，不存正文
-- 副本；正文在 messages 等原始存储中，引用悬空时读端降级
-- 占位。schema_version 与 JSON 内一致，冗余成列供迁移/巡检；
-- snapshot_bytes/body_bytes 供体积叫停统计（平均比 > 2 叫停）。
CREATE TABLE IF NOT EXISTS turn_view_snapshots (
	turn_id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL DEFAULT '',
	run_id TEXT NOT NULL DEFAULT '',
	schema_version INTEGER NOT NULL,
	revision INTEGER NOT NULL DEFAULT 0,
	outcome TEXT NOT NULL DEFAULT '',
	tombstone INTEGER NOT NULL DEFAULT 0,
	snapshot_bytes INTEGER NOT NULL DEFAULT 0,
	body_bytes INTEGER NOT NULL DEFAULT 0,
	snapshot_json TEXT NOT NULL,
	started_at TEXT NOT NULL DEFAULT '',
	finished_at TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_turn_snapshots_session ON turn_view_snapshots(session_id, started_at ASC, turn_id ASC);
`

// 懒建表（P3）：eval/task_board 是可选运行态，app 日常运行
// 用不到，默认 schema 不再建空表；首次写入时由 stores.go 的
// ensureLazyTable 建表，存量非空表原样兼容、空表打开时清理。
const taskBoardDDL = `
CREATE TABLE IF NOT EXISTS task_board (
	id TEXT PRIMARY KEY,
	root_run_id TEXT NOT NULL,
	title TEXT NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	owner_agent_id TEXT NOT NULL DEFAULT '',
	deps_json TEXT NOT NULL DEFAULT '[]',
	artifact TEXT NOT NULL DEFAULT '',
	version INTEGER NOT NULL DEFAULT 1,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_task_board_root ON task_board(root_run_id, created_at ASC);
`

const evalDDL = `
CREATE TABLE IF NOT EXISTS eval_runs (
	id TEXT PRIMARY KEY,
	suite_id TEXT NOT NULL,
	pass_rate REAL NOT NULL DEFAULT 0,
	total_tokens INTEGER NOT NULL DEFAULT 0,
	total_cost_usd REAL NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_eval_runs_suite ON eval_runs(suite_id, created_at DESC);

CREATE TABLE IF NOT EXISTS eval_results (
	id TEXT PRIMARY KEY,
	eval_run_id TEXT NOT NULL,
	case_id TEXT NOT NULL,
	passed INTEGER NOT NULL DEFAULT 0,
	summary TEXT NOT NULL DEFAULT '',
	details_json TEXT NOT NULL DEFAULT '',
	tokens INTEGER NOT NULL DEFAULT 0,
	cost_usd REAL NOT NULL DEFAULT 0,
	replay_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_eval_results_run ON eval_results(eval_run_id);
`
