package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/flint-way/core/store"
	_ "modernc.org/sqlite"
)

func tableSet(t *testing.T, st *Store) map[string]bool {
	t.Helper()
	rows, err := st.db.Query(`SELECT name FROM sqlite_master WHERE type='table'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out[n] = true
	}
	return out
}

// P3：新库只建 core 运行态表；eval/task_board 懒建、
// 业务表永不进 core；读路径不把空表建回来。
func TestOwnershipLazyAndBusinessTables(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	b := st.Bundle()

	tables := tableSet(t, st)
	for _, name := range store.RuntimeTables {
		if !tables[name] {
			t.Errorf("运行态表 %s 未建", name)
		}
	}
	for _, name := range append(store.LazyTables, store.AppBusinessTables...) {
		if tables[name] {
			t.Errorf("表 %s 不应在 core 默认 schema 中", name)
		}
	}
	// 读路径：空结果/未找到，且不建表
	if _, err := b.TaskBoard.GetTask(ctx, "x"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetTask 空表 err=%v", err)
	}
	if got, err := b.Evals.ListRuns(ctx, "", 0); err != nil || len(got) != 0 {
		t.Errorf("ListRuns 空表 got=%v err=%v", got, err)
	}
	if tableSet(t, st)["task_board"] || tableSet(t, st)["eval_runs"] {
		t.Fatal("读路径把懒建表建回来了")
	}
	// 写路径懒建且可读回
	if err := b.TaskBoard.CreateTask(ctx, &store.BoardTaskRecord{ID: "t1", RootRunID: "r1", Title: "x"}); err != nil {
		t.Fatal(err)
	}
	if err := b.Evals.SaveRun(ctx, &store.EvalRunRecord{ID: "e1", SuiteID: "s1"}); err != nil {
		t.Fatal(err)
	}
	tables = tableSet(t, st)
	for _, name := range store.LazyTables {
		if !tables[name] {
			t.Errorf("写入后懒建表 %s 未建", name)
		}
	}
}

// P3：存量空表打开即清理，非空表原样保留（存量不迁）。
func TestDropEmptyLazyTablesKeepsData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(taskBoardDDL + evalDDL); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO eval_runs (id, suite_id, created_at) VALUES ('e1','s1','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	tables := tableSet(t, st)
	if tables["task_board"] || tables["eval_results"] {
		t.Error("存量空表未清理")
	}
	if !tables["eval_runs"] {
		t.Fatal("非空 eval_runs 被误删")
	}
	run, err := st.Bundle().Evals.GetRun(context.Background(), "e1")
	if err != nil || run.SuiteID != "s1" {
		t.Errorf("存量数据读回失败 run=%+v err=%v", run, err)
	}
}
