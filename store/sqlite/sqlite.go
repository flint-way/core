package sqlite

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/flint-way/core/presenter"
	"github.com/flint-way/core/store"
	_ "modernc.org/sqlite"
)

// Option 配置 SQLite Store 的可选行为。
type Option func(*options)

type options struct {
	auditJSONLPath string
	traceJSONLDir  string
	// presenterMaxBytes 是单份 TurnViewSnapshot 的字节预算
	// （超限先瘦身、仍超叫停报错）；<=0 用默认值。
	presenterMaxBytes int
	// presenterRefResolver 判断快照引用指向的原始内容是否
	// 仍存在；读出时悬空引用降级标记（不回写）。
	presenterRefResolver presenter.RefResolver
}

// WithPresenterMaxBytes 设置单份 presenter 快照字节预算。
func WithPresenterMaxBytes(n int) Option {
	return func(o *options) { o.presenterMaxBytes = n }
}

// WithPresenterRefResolver 设置快照引用悬空判定（原始内容
// 清理策略与快照解耦：resolver 返回 false 的引用读出时
// 标记 Missing 并清空预览，端侧渲染占位）。
func WithPresenterRefResolver(r presenter.RefResolver) Option {
	return func(o *options) { o.presenterRefResolver = r }
}

// WithAuditJSONL 在写入 SQLite audit_logs 的同时，追加写入 JSONL 文件。
func WithAuditJSONL(path string) Option {
	return func(o *options) {
		o.auditJSONLPath = strings.TrimSpace(path)
	}
}

// WithTraceJSONL 在写入 SQLite traces 的同时，按 run_id 追加写入 JSONL 文件到指定目录。
func WithTraceJSONL(dir string) Option {
	return func(o *options) {
		o.traceJSONLDir = strings.TrimSpace(dir)
	}
}

// Store 封装基于纯 Go modernc.org/sqlite 的持久化存储引擎。
type Store struct {
	db      *sql.DB
	opts    options
	jsonlMu sync.Mutex
}

// Open 打开或初始化 SQLite 数据库（支持文件路径与 ":memory:"）。
func Open(dsn string, opts ...Option) (*Store, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("sqlite: empty dsn")
	}
	var cfg options
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	isMemory := dsn == ":memory:" || strings.HasPrefix(dsn, "file::memory:")
	if !isMemory {
		dir := filepath.Dir(dsn)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("sqlite: mkdir %s: %w", dir, err)
			}
		}
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("sqlite: open %s: %w", dsn, err)
	}
	// 单连接池避免 SQLite 写锁 SQLITE_BUSY 竞争
	db.SetMaxOpenConns(1)

	pragmas := []string{
		"PRAGMA foreign_keys = ON;",
		"PRAGMA busy_timeout = 5000;",
	}
	if !isMemory {
		pragmas = append(pragmas, "PRAGMA journal_mode = WAL;", "PRAGMA synchronous = NORMAL;")
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("sqlite: %s: %w", p, err)
		}
	}

	if _, err := db.Exec(schemaDDL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite: init schema: %w", err)
	}
	// P3 清理存量空表：eval_*/task_board 若存在且为空直接
	// DROP（新库默认不建、首次写入懒建）；非空原样保留，
	// 存量数据不迁移、不删除。
	if err := dropEmptyLazyTables(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite: drop empty lazy tables: %w", err)
	}

	return &Store{db: db, opts: cfg}, nil
}

// Close 关闭底层 SQLite 连接。
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// Bundle 返回聚合全部领域接口的 store.Bundle。
func (s *Store) Bundle() store.Bundle {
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
		Presenter:   s.PresenterSnapshots(),
		Closer:      s,
	}
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}
	}
	return t
}

func (s *Store) appendJSONL(path string, v any) error {
	if path == "" {
		return nil
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.jsonlMu.Lock()
	defer s.jsonlMu.Unlock()
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(data, '\n'))
	return err
}

// buildFTSQuery 将任意用户输入转为安全的 FTS5 前缀/词项查询，避免特殊符号语法错误。
func buildFTSQuery(raw string) string {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		return ""
	}
	parts := make([]string, 0, len(fields))
	for _, f := range fields {
		clean := strings.ReplaceAll(f, `"`, `""`)
		if clean != "" {
			parts = append(parts, `"`+clean+`"*`)
		}
	}
	return strings.Join(parts, " ")
}

// dropEmptyLazyTables 删除存在但为空的可选表（eval_results
// 先于 eval_runs，无外键依赖顺序仅为可读性）。
func dropEmptyLazyTables(db *sql.DB) error {
	for _, table := range []string{"eval_results", "eval_runs", "task_board"} {
		var n int
		err := db.QueryRow(
			`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table,
		).Scan(&n)
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		var rows int
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&rows); err != nil {
			return err
		}
		if rows == 0 {
			if _, err := db.Exec(`DROP TABLE ` + table); err != nil {
				return err
			}
		}
	}
	return nil
}
