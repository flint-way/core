package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flint-way/core/tool"
)

func TestPreemptDuringStreamingDiscardsPartialAndReanswers(t *testing.T) {
	var round atomic.Int32
	var secondReqBody string
	var bodyMu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		n := round.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		if n == 1 {
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"stale-half-reply\"}}]}\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			<-r.Context().Done()
			return
		}

		bodyMu.Lock()
		secondReqBody = string(raw)
		bodyMu.Unlock()
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"fresh-master-answer\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL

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
			if strings.Contains(chunk, "stale-half-reply") {
				once.Do(func() { close(gotChunk) })
			}
		})
		resCh <- res{out, err}
	}()

	select {
	case <-gotChunk:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial stream chunk")
	}

	_, preempted := a.Preempt("answer this instead", nil)
	if !preempted {
		t.Fatal("expected Preempt to report preempted=true while running")
	}

	got := <-resCh
	if got.err != nil {
		t.Fatalf("RunStream returned unexpected error: %v", got.err)
	}
	if got.out != "fresh-master-answer" {
		t.Fatalf("got %q, want %q (partial should be discarded)", got.out, "fresh-master-answer")
	}

	bodyMu.Lock()
	req2 := secondReqBody
	bodyMu.Unlock()
	if strings.Contains(req2, "stale-half-reply") {
		t.Fatalf("second request should not contain discarded partial reply: %s", req2)
	}
	if !strings.Contains(req2, "answer this instead") {
		t.Fatalf("second request missing preempt prompt: %s", req2)
	}

	evMu.Lock()
	defer evMu.Unlock()
	if len(preemptEvents) == 0 || !preemptEvents[0].DiscardedPartial || preemptEvents[0].NewMessage != "answer this instead" {
		t.Fatalf("unexpected preempt events: %+v", preemptEvents)
	}
}

func TestMasterModeSubmitInputAutoPreemptsAndClearsStaleQueue(t *testing.T) {
	var round atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := round.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if n == 1 {
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"first-stream\"}}]}\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	a.SetMasterMode(true)
	if !a.IsMasterMode() || !a.GetRunStatus().MasterMode {
		t.Fatal("expected MasterMode to be enabled")
	}

	gotChunk := make(chan struct{})
	var once sync.Once
	resCh := make(chan error, 1)
	go func() {
		_, err := a.RunStream(context.Background(), "start", func(chunk string) {
			if strings.Contains(chunk, "first-stream") {
				once.Do(func() { close(gotChunk) })
			}
		})
		resCh <- err
	}()

	select {
	case <-gotChunk:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for stream")
	}

	// Queue stale items from old topic while stream is active
	a.Enqueue(EnqueueRequest{Message: "stale follow-up", Mode: InputModeFollowUp})
	a.Enqueue(EnqueueRequest{Message: "stale inject", Mode: InputModeInject})

	// SubmitInput without explicit Mode should auto-preempt in MasterMode
	item, preempted := a.SubmitInput(EnqueueRequest{Message: "master override"})
	if !preempted || item.Mode != InputModePreempt {
		t.Fatalf("expected auto-preempt in MasterMode, got preempted=%v mode=%s", preempted, item.Mode)
	}

	if err := <-resCh; err != nil {
		t.Fatalf("RunStream failed: %v", err)
	}

	for _, m := range a.Messages {
		if strings.Contains(m.Message, "stale follow-up") || strings.Contains(m.Message, "stale inject") {
			t.Fatalf("stale queued message leaked into context: %+v", m)
		}
	}
}

type preemptReadTool struct {
	started chan struct{}
	aborted atomic.Bool
}

func (p *preemptReadTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{Name: "slow_read", Description: "slow read", Parameters: map[string]any{"type": "object"}}
}
func (p *preemptReadTool) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{Category: tool.CategoryRead, ReadOnly: true}
}
func (p *preemptReadTool) Execute(ctx context.Context, _ string) (string, error) {
	close(p.started)
	<-ctx.Done()
	p.aborted.Store(true)
	return "", ctx.Err()
}

func TestPreemptCancelsSlowReadOnlyToolImmediatelyAndSkipsDoomLoop(t *testing.T) {
	var round atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := round.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			tc := ToolCall{ID: "call-1", Type: "function", Function: Function{Name: "slow_read", Arguments: "{}"}}
			b, _ := json.Marshal(tc)
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-1\",\"type\":\"function\",\"function\":{\"name\":\"slow_read\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n"))
			_ = b
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"pivoted\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	rt := &preemptReadTool{started: make(chan struct{})}
	_ = a.Register(rt)

	resCh := make(chan string, 1)
	go func() {
		out, _ := a.Run(context.Background(), "run slow read")
		resCh <- out
	}()

	select {
	case <-rt.started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for slow_read to start")
	}

	_, preempted := a.Preempt("stop reading and answer", nil)
	if !preempted {
		t.Fatal("expected preempted=true")
	}

	out := <-resCh
	if out != "pivoted" {
		t.Fatalf("got %q, want pivoted", out)
	}
	if !rt.aborted.Load() {
		t.Fatal("expected slow_read ctx to be canceled immediately on Preempt")
	}
}

type preemptWriteTool struct {
	started   chan struct{}
	completed atomic.Bool
}

func (p *preemptWriteTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{Name: "safe_write", Description: "write", Parameters: map[string]any{"type": "object"}}
}
func (p *preemptWriteTool) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{Category: tool.CategoryWrite, SideEffect: true, MutatesFS: true}
}
func (p *preemptWriteTool) Execute(ctx context.Context, _ string) (string, error) {
	close(p.started)
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(60 * time.Millisecond):
		p.completed.Store(true)
		return "written", nil
	}
}

func TestPreemptDoesNotAbortInFlightWriteTool(t *testing.T) {
	var round atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := round.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-w\",\"type\":\"function\",\"function\":{\"name\":\"safe_write\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"after-write\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	a.PermissionMode = PermissionAuto
	wt := &preemptWriteTool{started: make(chan struct{})}
	_ = a.Register(wt)

	resCh := make(chan string, 1)
	go func() {
		out, _ := a.Run(context.Background(), "write safely")
		resCh <- out
	}()

	select {
	case <-wt.started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for safe_write")
	}

	a.Preempt("next task", nil)
	out := <-resCh
	if !wt.completed.Load() {
		t.Fatal("in-flight mutating write tool must complete safely despite soft Preempt")
	}
	if out != "after-write" {
		t.Fatalf("got %q, want after-write", out)
	}
}

func TestPreemptUnblocksPendingConfirm(t *testing.T) {
	var round atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := round.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-c\",\"type\":\"function\",\"function\":{\"name\":\"safe_write\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"unblocked\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	a.PermissionMode = PermissionAsk
	a.SetRiskyTools([]string{"safe_write"})
	wt := &preemptWriteTool{started: make(chan struct{})}
	_ = a.Register(wt)

	confirmWaiting := make(chan struct{})
	a.SetInteractionHandler(InteractionFuncs{
		OnConfirmTool: func(ctx context.Context, _ ToolCall) (bool, string) {
			close(confirmWaiting)
			<-ctx.Done()
			return false, "preempted"
		},
	})

	resCh := make(chan string, 1)
	go func() {
		out, _ := a.Run(context.Background(), "ask confirm")
		resCh <- out
	}()

	select {
	case <-confirmWaiting:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ConfirmTool")
	}

	a.Preempt("skip that and reply", nil)
	out := <-resCh
	if out != "unblocked" {
		t.Fatalf("got %q, want unblocked", out)
	}
	if wt.completed.Load() {
		t.Fatal("tool should not execute after confirm was unblocked by Preempt")
	}
}
