package agent

import (
	"strings"
	"testing"
)

func TestNoteReadOnlyCallCountsRepeats(t *testing.T) {
	a := &Agent{}
	if got := a.noteReadOnlyCall("read_file", `{"path":"a.go"}`); got != 1 {
		t.Fatalf("first call = %d, want 1", got)
	}
	// 参数键序不同应视为同一调用
	if got := a.noteReadOnlyCall("read_file", `{ "path" : "a.go" }`); got != 2 {
		t.Fatalf("repeat call = %d, want 2", got)
	}
	if got := a.noteReadOnlyCall("read_file", `{"path":"b.go"}`); got != 1 {
		t.Fatalf("different args = %d, want 1", got)
	}
	if got := a.noteReadOnlyCall("grep_search", `{"path":"a.go"}`); got != 1 {
		t.Fatalf("different tool = %d, want 1", got)
	}
	a.resetSeenReadOnlyCalls()
	if got := a.noteReadOnlyCall("read_file", `{"path":"a.go"}`); got != 1 {
		t.Fatalf("after reset = %d, want 1", got)
	}
}

func TestRepeatHint(t *testing.T) {
	if repeatHint("read_file", 1) != "" {
		t.Fatal("first call should have no hint")
	}
	h := repeatHint("read_file", 3)
	if !strings.Contains(h, "第 3 次") || !strings.Contains(h, "不要再重复") {
		t.Fatalf("unexpected hint: %q", h)
	}
}
