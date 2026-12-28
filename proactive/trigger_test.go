package proactive

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeClock 是可手动推进的并发安全假时钟。
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock(t time.Time) *fakeClock { return &fakeClock{t: t} }
func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}
func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

// captureEmit 收集触发源发射的唤醒。
type captureEmit struct {
	mu sync.Mutex
	ws []Wakeup
}

func (c *captureEmit) emit(w Wakeup) bool {
	c.mu.Lock()
	c.ws = append(c.ws, w)
	c.mu.Unlock()
	return true
}
func (c *captureEmit) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.ws)
}
func (c *captureEmit) all() []Wakeup {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Wakeup(nil), c.ws...)
}

func TestCronTriggerFiresWithFakeClock(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 28, 8, 59, 30, 0, time.UTC))
	tr, err := NewCronTrigger("morning", "0 9 * * *", "今日简报")
	if err != nil {
		t.Fatal(err)
	}
	if got := tr.Next(clock.Now()); got.Hour() != 9 || got.Minute() != 0 {
		t.Fatalf("Next=%v want 09:00", got)
	}
	tr.SetClock(clock.Now)
	tr.SetPollInterval(2 * time.Millisecond)
	cap := &captureEmit{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := tr.Start(ctx, cap.emit); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	if cap.count() != 0 {
		t.Fatalf("fired before due: %d", cap.count())
	}
	clock.Advance(time.Minute) // 09:00:30
	waitFor(t, "cron fire", func() bool { return cap.count() == 1 })
	w := cap.all()[0]
	if w.TriggerID != "morning" || w.Kind != "cron" || w.Reason != "今日简报" {
		t.Fatalf("wakeup wrong: %+v", w)
	}
	if w.Metadata["scheduled_at"] == "" || w.DedupKey == "" {
		t.Fatalf("scheduled metadata missing: %+v", w)
	}
	// 次日同一时刻再次触发，且不补发错过的中间时刻。
	clock.Advance(24 * time.Hour)
	waitFor(t, "cron second fire", func() bool { return cap.count() == 2 })
	if cap.all()[0].DedupKey == cap.all()[1].DedupKey {
		t.Fatal("dedup keys must differ per slot")
	}
}

func TestCronTriggerInvalid(t *testing.T) {
	if _, err := NewCronTrigger("", "0 9 * * *", "x"); err == nil {
		t.Fatal("empty id must error")
	}
	if _, err := NewCronTrigger("a", "not cron", "x"); err == nil {
		t.Fatal("invalid spec must error")
	}
}

func TestIntervalTrigger(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC))
	tr, err := NewIntervalTrigger("tick", time.Hour, "巡检")
	if err != nil {
		t.Fatal(err)
	}
	tr.SetClock(clock.Now)
	tr.SetPollInterval(2 * time.Millisecond)
	cap := &captureEmit{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := tr.Start(ctx, cap.emit); err != nil {
		t.Fatal(err)
	}
	clock.Advance(59 * time.Minute)
	time.Sleep(30 * time.Millisecond)
	if cap.count() != 0 {
		t.Fatal("fired early")
	}
	clock.Advance(2 * time.Minute)
	waitFor(t, "interval fire", func() bool { return cap.count() == 1 })

	if _, err := NewIntervalTrigger("x", 0, "y"); err == nil {
		t.Fatal("zero interval must error")
	}
}

func TestIntervalTriggerFireImmediately(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC))
	tr, _ := NewIntervalTrigger("now", time.Hour, "立即", WithFireImmediately())
	tr.SetClock(clock.Now)
	tr.SetPollInterval(2 * time.Millisecond)
	cap := &captureEmit{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = tr.Start(ctx, cap.emit)
	waitFor(t, "immediate fire", func() bool { return cap.count() == 1 })
}

func TestEventTriggerDedupWindow(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC))
	tr, _ := NewEventTrigger("file", "文件变化", time.Hour)
	tr.SetClock(clock.Now)
	if tr.Push(PushEvent{Key: "a"}) {
		t.Fatal("push before start must be rejected")
	}
	cap := &captureEmit{}
	ctx, cancel := context.WithCancel(context.Background())
	_ = tr.Start(ctx, cap.emit)
	if !tr.Push(PushEvent{Key: "a", Payload: "p1"}) {
		t.Fatal("first push must accept")
	}
	if tr.Push(PushEvent{Key: "a", Payload: "p1 again"}) {
		t.Fatal("duplicate key must reject")
	}
	if !tr.Push(PushEvent{Payload: "no key"}) || !tr.Push(PushEvent{Payload: "no key"}) {
		t.Fatal("empty key must not dedup")
	}
	clock.Advance(2 * time.Hour)
	if !tr.Push(PushEvent{Key: "a", Payload: "p2"}) {
		t.Fatal("key after window must accept")
	}
	if got := cap.all()[0]; got.Reason != "文件变化" || got.DedupKey != "a" || got.Kind != "event" {
		t.Fatalf("wakeup wrong: %+v", got)
	}
	cancel()
	if tr.Push(PushEvent{Key: "b"}) {
		t.Fatal("push after stop must reject")
	}
}

func TestTaskDoneTrigger(t *testing.T) {
	tr, _ := NewTaskDoneTrigger("bg", "后台任务完成")
	if tr.Done("t1", "ok", nil) {
		t.Fatal("done before start must reject")
	}
	cap := &captureEmit{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = tr.Start(ctx, cap.emit)

	cb := tr.Callback("t1")
	cb("结果", nil)
	cb("结果", nil) // 重复回调去重
	if cap.count() != 1 {
		t.Fatalf("count=%d want 1", cap.count())
	}
	w := cap.all()[0]
	if w.Payload != "结果" || w.Metadata["task_id"] != "t1" || w.Metadata["status"] != "ok" {
		t.Fatalf("wakeup wrong: %+v", w)
	}
	if !tr.Done("t2", "", errors.New("boom")) {
		t.Fatal("error done must notify by default")
	}
	w = cap.all()[1]
	if w.Metadata["status"] != "error" || !strings.Contains(w.Payload, "boom") {
		t.Fatalf("error wakeup wrong: %+v", w)
	}

	quiet, _ := NewTaskDoneTrigger("bg2", "x", WithNotifyOnError(false))
	_ = quiet.Start(ctx, cap.emit)
	if quiet.Done("t3", "", errors.New("boom")) {
		t.Fatal("notifyOnError=false must suppress failure")
	}
	if !quiet.Done("t3", "重试成功", nil) {
		t.Fatal("success after suppressed failure must accept")
	}
}

func TestWebhookTrigger(t *testing.T) {
	tr, _ := NewWebhookTrigger("hook", "外部回调", WithWebhookToken("secret"))
	srv := httptest.NewServer(tr.Handler())
	defer srv.Close()
	cap := &captureEmit{}

	post := func(body, ctype, token string) (int, map[string]any) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(body))
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		if token != "" {
			req.Header.Set("X-Proactive-Token", token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	if code, _ := post("{}", "application/json", "secret"); code != http.StatusServiceUnavailable {
		t.Fatalf("before start: %d want 503", code)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = tr.Start(ctx, cap.emit)

	if code, _ := post("{}", "application/json", "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("bad token: %d want 401", code)
	}
	if code, _ := post("{}", "application/json", ""); code != http.StatusUnauthorized {
		t.Fatalf("no token: %d want 401", code)
	}
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %d want 405", resp.StatusCode)
	}

	code, out := post(`{"payload":"部署完成","dedup_key":"deploy-1","metadata":{"env":"prod"}}`, "application/json", "secret")
	if code != http.StatusAccepted || out["accepted"] != true {
		t.Fatalf("json post: %d %v", code, out)
	}
	code, out = post(`{"payload":"部署完成","dedup_key":"deploy-1"}`, "application/json", "secret")
	if code != http.StatusOK || out["duplicate"] != true {
		t.Fatalf("duplicate: %d %v", code, out)
	}
	// Bearer token + 原始 body
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"?dedup_key=raw-1", strings.NewReader("raw payload"))
	req.Header.Set("Authorization", "Bearer secret")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusAccepted {
		t.Fatalf("raw post: %d want 202", resp2.StatusCode)
	}
	if code, _ := post("{bad json", "application/json", "secret"); code != http.StatusBadRequest {
		t.Fatalf("bad json: %d want 400", code)
	}

	ws := cap.all()
	if len(ws) != 2 {
		t.Fatalf("wakeups=%d want 2", len(ws))
	}
	if ws[0].Payload != "部署完成" || ws[0].Reason != "外部回调" || ws[0].Metadata["env"] != "prod" || ws[0].Kind != "webhook" {
		t.Fatalf("json wakeup wrong: %+v", ws[0])
	}
	if ws[1].Payload != "raw payload" || ws[1].DedupKey != "raw-1" {
		t.Fatalf("raw wakeup wrong: %+v", ws[1])
	}
}
