package proactive

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

// FileStore 重启后历史保留：同一 DedupKey/内容被门控抑制，不重复投递。
func TestFileStoreRestartDedup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deliveries.json")
	now := time.Now()
	store, err := NewFileStore(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	d := Delivery{
		ID: "d1", Title: "晨报", Body: "今日晨报内容", Source: "morning-briefing",
		Kind: "cron", DedupKey: "morning-briefing@2026-12-29", Hash: ContentHash("今日晨报内容"),
		CreatedAt: now,
	}
	if err := store.Append(context.Background(), d); err != nil {
		t.Fatal(err)
	}

	// 模拟重启：新实例读同一文件。
	store2, err := NewFileStore(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	history, err := store2.Recent(context.Background(), 200)
	if err != nil || len(history) != 1 || history[0].DedupKey != d.DedupKey {
		t.Fatalf("重启后历史丢失: %+v err=%v", history, err)
	}
	gate := NewRuleGate(GateConfig{DedupWindow: 24 * time.Hour})
	// 同 DedupKey、正文微变 → 仍抑制。
	dec := gate.Judge(context.Background(), Candidate{
		Wakeup:  Wakeup{TriggerID: "morning-briefing", DedupKey: d.DedupKey},
		Output:  "今日晨报内容（微变）",
		Now:     now.Add(time.Hour),
		History: history,
	})
	if dec.Allow {
		t.Fatalf("重启后同 DedupKey 应抑制，got %+v", dec)
	}
	// 同内容、不同 key → 内容去重抑制。
	dec = gate.Judge(context.Background(), Candidate{
		Wakeup:  Wakeup{TriggerID: "other", DedupKey: "other@x"},
		Output:  "今日晨报内容",
		Now:     now.Add(time.Hour),
		History: history,
	})
	if dec.Allow {
		t.Fatalf("重启后同内容应抑制，got %+v", dec)
	}
	// 新 key 新内容 → 放行。
	dec = gate.Judge(context.Background(), Candidate{
		Wakeup:  Wakeup{TriggerID: "morning-briefing", DedupKey: "morning-briefing@2026-12-30"},
		Output:  "明日晨报内容",
		Now:     now.Add(25 * time.Hour),
		History: history,
	})
	if !dec.Allow {
		t.Fatalf("新 key 新内容应放行，got %+v", dec)
	}
}

// FileStore 有界淘汰。
func TestFileStoreBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deliveries.json")
	store, err := NewFileStore(path, 3)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		if err := store.Append(context.Background(), Delivery{
			ID: fmt.Sprintf("d%d", i), Body: "x", CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if store.Len() != 3 {
		t.Fatalf("FileStore 应只保留 3 条，got %d", store.Len())
	}
}

// dedupSet 有界：永久去重也不无界增长。
func TestDedupSetBounded(t *testing.T) {
	now := time.Now()
	d := newDedupSet(0, func() time.Time { return now })
	for i := 0; i < maxDedupEntries+500; i++ {
		now = now.Add(time.Millisecond)
		if !d.check(fmt.Sprintf("key-%d", i)) {
			t.Fatalf("新 key 应放行: %d", i)
		}
	}
	d.mu.Lock()
	n := len(d.seen)
	d.mu.Unlock()
	if n > maxDedupEntries {
		t.Fatalf("dedupSet 无界增长: %d > %d", n, maxDedupEntries)
	}
	// 最近 key 仍被记住。
	if d.check(fmt.Sprintf("key-%d", maxDedupEntries+499)) {
		t.Fatal("最近 key 应仍被去重")
	}
}
