package agent

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 混排回归：steer + 多个 preempt 混在队列里被一次抢占 drain 时，
// PreemptEventData.Items 必须带全部项的 id+mode（按队列顺序），
// NewMessage 取首个 preempt 项而不是队首的 steer。旧实现只带
// queued[0].Message，UI 拿到 steer 文本且其余项无从对账，表现为丢失。
func TestPreemptMixedQueueEventCarriesAllDrainedItems(t *testing.T) {
	var round atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := round.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if n == 1 {
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"stale\"}}]}\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"fresh\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	// 关掉 ClearStaleQueue 才能形成 steer/preempt 混排。
	a.SetMasterMode(true, MasterModePolicy{DiscardPartial: true, ClearStaleQueue: false})

	var preemptEvents []PreemptEventData
	var evMu sync.Mutex
	a.Subscribe(func(ev Event) {
		if ev.Type == EventPreempt {
			if data, ok := ev.Data.(PreemptEventData); ok {
				evMu.Lock()
				preemptEvents = append(preemptEvents, data)
				evMu.Unlock()
			}
		}
	})

	gotChunk := make(chan struct{})
	var once sync.Once
	type res struct {
		out string
		err error
	}
	resCh := make(chan res, 1)
	go func() {
		out, err := a.RunStream(context.Background(), "old prompt", func(chunk string) {
			if strings.Contains(chunk, "stale") {
				once.Do(func() { close(gotChunk) })
			}
		})
		resCh <- res{out, err}
	}()

	select {
	case <-gotChunk:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for initial chunk")
	}

	// 流式进行中混排入队：steer 在队首、preempt 在其后，
	// 最后一次 Preempt 触发取消并 drain 全部三项。
	steerItem, _ := a.Enqueue(EnqueueRequest{Message: "steer-first", Mode: InputModeSteer})
	preempt1, _ := a.Enqueue(EnqueueRequest{Message: "preempt-one", Mode: InputModePreempt})
	preempt2, preempted := a.Preempt("preempt-two", nil)
	if !preempted {
		t.Fatal("expected Preempt to report preempted=true")
	}

	select {
	case got := <-resCh:
		if got.err != nil {
			t.Fatalf("RunStream failed: %v", got.err)
		}
		if got.out != "fresh" {
			t.Fatalf("out = %q, want fresh", got.out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for RunStream")
	}

	evMu.Lock()
	defer evMu.Unlock()
	if len(preemptEvents) != 1 {
		t.Fatalf("expected 1 preempt event, got %+v", preemptEvents)
	}
	ev := preemptEvents[0]
	if ev.NewMessage != "preempt-one" {
		t.Fatalf("NewMessage = %q, want first preempt item %q (not queue-head steer)", ev.NewMessage, "preempt-one")
	}
	want := []PreemptItem{
		{ID: steerItem.ID, Mode: InputModeSteer, Message: "steer-first"},
		{ID: preempt1.ID, Mode: InputModePreempt, Message: "preempt-one"},
		{ID: preempt2.ID, Mode: InputModePreempt, Message: "preempt-two"},
	}
	if len(ev.Items) != len(want) {
		t.Fatalf("Items = %+v, want %+v", ev.Items, want)
	}
	for i := range want {
		if ev.Items[i] != want[i] {
			t.Fatalf("Items[%d] = %+v, want %+v", i, ev.Items[i], want[i])
		}
	}
	if a.QueuedCount() != 0 {
		t.Fatalf("queue should be drained, left %d", a.QueuedCount())
	}
}

// 模型错误时排队 followup 不得静默丢弃：错误原样上抛，followup
// 保留在队列里，并随 queue_deferred 事件回吐（id+mode 可对账）。
func TestFollowUpDeferredOnModelError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"bad key","code":"invalid_api_key"}}`))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	follow, _ := a.Enqueue(EnqueueRequest{Message: "排队后续任务", Mode: InputModeFollowUp})

	var deferred []QueueDeferredEventData
	var evMu sync.Mutex
	a.Subscribe(func(ev Event) {
		if ev.Type == EventQueueDeferred {
			if data, ok := ev.Data.(QueueDeferredEventData); ok {
				evMu.Lock()
				deferred = append(deferred, data)
				evMu.Unlock()
			}
		}
	})

	_, err := a.Run(context.Background(), "主任务")
	assertModelError(t, err, ModelErrAuth, http.StatusUnauthorized)

	if got := a.ListQueuedInputs(); len(got) != 1 || got[0].ID != follow.ID {
		t.Fatalf("followup must stay queued after model error, queue = %+v", got)
	}
	evMu.Lock()
	defer evMu.Unlock()
	if len(deferred) != 1 || deferred[0].Reason != "model_error" ||
		len(deferred[0].Items) != 1 || deferred[0].Items[0].ID != follow.ID ||
		deferred[0].Items[0].Mode != InputModeFollowUp {
		t.Fatalf("unexpected queue_deferred events: %+v", deferred)
	}
}

// 中断时排队 followup 同样回吐 queue_deferred 且保留在队列。
func TestFollowUpDeferredOnInterrupt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"生成中\"}}]}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	follow, _ := a.Enqueue(EnqueueRequest{Message: "中断后还要做的事", Mode: InputModeFollowUp})

	var deferred []QueueDeferredEventData
	var evMu sync.Mutex
	a.Subscribe(func(ev Event) {
		if ev.Type == EventQueueDeferred {
			if data, ok := ev.Data.(QueueDeferredEventData); ok {
				evMu.Lock()
				deferred = append(deferred, data)
				evMu.Unlock()
			}
		}
	})

	gotChunk := make(chan struct{})
	var once sync.Once
	errCh := make(chan error, 1)
	go func() {
		_, err := a.RunStream(context.Background(), "长任务", func(chunk string) {
			if strings.Contains(chunk, "生成中") {
				once.Do(func() { close(gotChunk) })
			}
		})
		errCh <- err
	}()

	select {
	case <-gotChunk:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for chunk")
	}
	if !a.Interrupt("用户停止") {
		t.Fatal("expected Interrupt to return true")
	}
	select {
	case err := <-errCh:
		if !IsInterrupted(err) {
			t.Fatalf("expected interrupted error, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for interrupted run")
	}

	if got := a.ListQueuedInputs(); len(got) != 1 || got[0].ID != follow.ID {
		t.Fatalf("followup must stay queued after interrupt, queue = %+v", got)
	}
	evMu.Lock()
	defer evMu.Unlock()
	if len(deferred) != 1 || deferred[0].Reason != "interrupted" ||
		len(deferred[0].Items) != 1 || deferred[0].Items[0].ID != follow.ID {
		t.Fatalf("unexpected queue_deferred events: %+v", deferred)
	}
}

// 步数耗尽软着陆后，排队 followup 必须在同一 Run 内续跑
// （新一轮步数预算），而不是随 Run 结束被丢弃。
func TestFollowUpRunsAfterStepLimitWrapUp(t *testing.T) {
	st := &confirmTool{name: "list_dir"}
	var round atomic.Int32
	var sawFollowUp atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		cur := round.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		switch {
		case cur <= 2:
			_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"list_dir","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n"))
		case cur == 3:
			// 第 3 轮必须是软着陆总结请求（禁用工具）。
			if !strings.Contains(string(body), "步数上限软着陆") || strings.Contains(string(body), `"tools"`) {
				t.Errorf("round 3 should be no-tools wrap-up, body: %s", body)
			}
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"软着陆总结\"},\"finish_reason\":\"stop\"}]}\n\n"))
		default:
			if strings.Contains(string(body), "排队后续任务") {
				sawFollowUp.Store(true)
			}
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"后续任务完成\"},\"finish_reason\":\"stop\"}]}\n\n"))
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	a.MaxStep = 2
	_ = a.Register(st)
	a.Enqueue(EnqueueRequest{Message: "排队后续任务", Mode: InputModeFollowUp})

	var deferredCount atomic.Int32
	a.Subscribe(func(ev Event) {
		if ev.Type == EventQueueDeferred {
			deferredCount.Add(1)
		}
	})

	out, err := a.RunStream(context.Background(), "持续探索", func(string) {})
	if err != nil {
		t.Fatalf("RunStream failed: %v", err)
	}
	if !strings.Contains(out, "软着陆总结") || !strings.Contains(out, "后续任务完成") {
		t.Fatalf("out should contain wrap-up summary and followup answer, got %q", out)
	}
	if !sawFollowUp.Load() {
		t.Fatal("followup message never reached the model")
	}
	if a.QueuedCount() != 0 {
		t.Fatalf("queue should be empty, left %d", a.QueuedCount())
	}
	if deferredCount.Load() != 0 {
		t.Fatalf("followup was consumed, queue_deferred must not fire (got %d)", deferredCount.Load())
	}
}

// 软着陆纳入 step 取消域：总结生成期间 Preempt 必须立即打断
// 总结流并转向新指令，而不是等总结跑完。
func TestPreemptCancelsSoftLandingWrapUp(t *testing.T) {
	st := &confirmTool{name: "list_dir"}
	var round atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		round.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		switch {
		case strings.Contains(string(body), "新指令"):
			// 抢占续跑轮次的历史里也含软着陆提示，必须先判新指令。
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"preempt-answer\"},\"finish_reason\":\"stop\"}]}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		case strings.Contains(string(body), "步数上限软着陆"):
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"wrapup-partial\"}}]}\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			<-r.Context().Done()
		default:
			_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"list_dir","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		}
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	a.MaxStep = 1
	_ = a.Register(st)

	gotWrapUp := make(chan struct{})
	var once sync.Once
	type res struct {
		out string
		err error
	}
	resCh := make(chan res, 1)
	go func() {
		out, err := a.RunStream(context.Background(), "探索", func(chunk string) {
			if strings.Contains(chunk, "wrapup-partial") {
				once.Do(func() { close(gotWrapUp) })
			}
		})
		resCh <- res{out, err}
	}()

	select {
	case <-gotWrapUp:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for wrap-up chunk")
	}
	if _, preempted := a.Preempt("新指令", nil); !preempted {
		t.Fatal("expected Preempt to report preempted=true during wrap-up")
	}

	select {
	case got := <-resCh:
		if got.err != nil {
			t.Fatalf("RunStream failed: %v", got.err)
		}
		if got.out != "preempt-answer" {
			t.Fatalf("out = %q, want preempt-answer (wrap-up partial discarded)", got.out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout: preempt did not cancel soft-landing wrap-up")
	}
}

// 模型截断上抛：finish_reason=length 时半截文本保留展示，
// 但 Run 必须返回 truncated 分类错误，而不是空白/半截成功。
func TestTruncatedTextSurfacesModelError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"写到一半\"},\"finish_reason\":\"length\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	out, err := a.RunStream(context.Background(), "写长文", func(string) {})
	me := assertModelError(t, err, ModelErrTruncated, 0)
	if me.Code != "length" || me.Retryable {
		t.Fatalf("unexpected truncated error fields: %+v", me)
	}
	if !strings.Contains(out, "写到一半") {
		t.Fatalf("partial text should be preserved for display, out = %q", out)
	}
}

// 截断的工具调用绝不执行：参数可能被截，返回 truncated 错误。
func TestTruncatedToolCallNotExecuted(t *testing.T) {
	st := &confirmTool{name: "list_dir"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"list_dir","arguments":"{\"path\":\"/tmp"}}]},"finish_reason":"length"}]}` + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	_ = a.Register(st)

	_, err := a.Run(context.Background(), "列目录")
	assertModelError(t, err, ModelErrTruncated, 0)
	if st.executed.Load() {
		t.Fatal("truncated tool call must not be executed")
	}
	var me *ModelError
	if !errors.As(err, &me) || me.Title() != "模型输出被截断" {
		t.Fatalf("unexpected truncated title: %v", err)
	}
}
