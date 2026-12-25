package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/flint-way/core/tool"
)

// fakeEchoTool 一个最小工具，用于驱动 execTool 走完整路径。
type fakeEchoTool struct{ out string }

func (f *fakeEchoTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{Name: "fake_echo", Description: "echo"}
}
func (f *fakeEchoTool) Execute(_ context.Context, _ string) (string, error) {
	return f.out, nil
}

func TestAutoRememberLessonThresholdAndDedup(t *testing.T) {
	store := NewExperienceStore(t.TempDir(), t.TempDir())
	a := &Agent{ExperienceStore: store, EnableExperience: true}
	_ = a // 无订阅者时 emitEvent 内部安全，无需 stub

	// MinCount=2：第一次不写，第二次写
	a.autoRememberLesson(AutoLesson{Key: "k1", Lesson: "L1", MinCount: 2})
	if n := len(store.List("")); n != 0 {
		t.Fatalf("first trigger should be below threshold, got %d", n)
	}
	a.autoRememberLesson(AutoLesson{Key: "k1", Lesson: "L1", MinCount: 2})
	if n := len(store.List("")); n != 1 {
		t.Fatalf("second trigger should persist, got %d", n)
	}
	got := store.List("")
	if got[0].Category != "pitfall" || !strings.Contains(strings.Join(got[0].Tags, ","), "auto") {
		t.Fatalf("unexpected persisted lesson: %+v", got[0])
	}
	// 同 lesson 再次写入 → Remember 去重，不新增
	a.autoRememberLesson(AutoLesson{Key: "k1", Lesson: "L1", MinCount: 2})
	if n := len(store.List("")); n != 1 {
		t.Fatalf("dedup failed, got %d", n)
	}
}

func TestAutoRememberLessonDisabled(t *testing.T) {
	a := &Agent{}                                           // EnableExperience=false
	a.autoRememberLesson(AutoLesson{Key: "k", Lesson: "L"}) // must not panic
	if a.lessonCounts != nil && a.lessonCounts.Len() != 0 {
		t.Fatal("should not count when disabled")
	}
}

func TestFirstLineOr(t *testing.T) {
	cases := map[string]string{
		"a\nb":   "a",
		"  x y ": "x y",
		"":       "(空)",
	}
	for in, want := range cases {
		if got := firstLineOr(in, 10); got != want {
			t.Errorf("firstLineOr(%q)=%q want %q", in, got, want)
		}
	}
	if got := firstLineOr("abcdef", 3); !strings.HasSuffix(got, "…") {
		t.Fatalf("truncation marker missing: %q", got)
	}
}
