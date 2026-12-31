package localtools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileHistoryMarkAndUndoToRollsBackTransaction(t *testing.T) {
	root := t.TempDir()
	h := NewFileHistory()

	a := filepath.Join(root, "a.txt")
	b := filepath.Join(root, "b.txt")
	if err := os.WriteFile(a, []byte("A0"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 事务开始前的基线：改一次 a，并打标记
	h.RecordBeforeWrite(a)
	if err := os.WriteFile(a, []byte("A1"), 0o644); err != nil {
		t.Fatal(err)
	}
	mark := h.Mark()

	// 事务内：a 再改两次（含新建 b），模拟 agent 的多次 edit_file / write_file
	h.RecordBeforeWrite(a)
	_ = os.WriteFile(a, []byte("A2"), 0o644)
	h.RecordBeforeWrite(b) // b 不存在 → Existed=false
	_ = os.WriteFile(b, []byte("B1"), 0o644)
	h.RecordBeforeWrite(a)
	_ = os.WriteFile(a, []byte("A3"), 0o644)

	if got := string(mustRead(t, a)); got != "A3" {
		t.Fatalf("precondition: a should be A3, got %q", got)
	}

	restored, errs := h.UndoTo(mark)
	if len(errs) != 0 {
		t.Fatalf("unexpected rollback errors: %v", errs)
	}
	if len(restored) != 3 {
		t.Fatalf("expected 3 restores, got %d: %v", len(restored), restored)
	}
	if got := string(mustRead(t, a)); got != "A1" {
		t.Fatalf("a should be back to A1 (transaction start), got %q", got)
	}
	if _, err := os.Stat(b); !os.IsNotExist(err) {
		t.Fatalf("b was created inside transaction and must be removed, stat err=%v", err)
	}
	if got := h.Mark(); got != mark {
		t.Fatalf("stack depth should return to mark=%d, got %d", mark, got)
	}

	// 事务前的基线改动仍可单独撤销 → 回到 A0
	if _, err := h.UndoLast(); err != nil {
		t.Fatal(err)
	}
	if got := string(mustRead(t, a)); got != "A0" {
		t.Fatalf("baseline undo should restore A0, got %q", got)
	}
}

func TestFileHistoryUndoToToleratesBadMarkAndPartialFailure(t *testing.T) {
	root := t.TempDir()
	h := NewFileHistory()

	// 负数 / 超深 mark 不 panic
	if r, e := h.UndoTo(-1); len(r) != 0 || len(e) != 0 {
		t.Fatalf("negative mark on empty stack should be no-op, got %v %v", r, e)
	}
	if r, e := h.UndoTo(100); len(r) != 0 || len(e) != 0 {
		t.Fatalf("oversized mark on empty stack should be no-op, got %v %v", r, e)
	}

	// 回滚一个被外部删掉父目录的文件 → 单文件失败但不中断，错误可读
	p := filepath.Join(root, "sub", "x.txt")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte("X"), 0o644)
	h.RecordBeforeWrite(p)
	_ = os.WriteFile(p, []byte("X2"), 0o644)
	_ = os.RemoveAll(filepath.Dir(p))

	restored, errs := h.UndoTo(0)
	if len(restored) != 0 {
		t.Fatalf("nothing should be restored when parent dir vanished, got %v", restored)
	}
	if len(errs) != 1 || !strings.Contains(errs[0], p) || !strings.Contains(errs[0], "恢复失败") {
		t.Fatalf("expected one readable error for %s, got %v", p, errs)
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
