package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flint-way/core/multiagent"
	"github.com/flint-way/core/provider"
	"github.com/flint-way/core/store"
	"github.com/flint-way/core/store/sqlite"
	"github.com/flint-way/core/tool"
)

type v2DangerousWriteTool struct{}

func (t *v2DangerousWriteTool) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{
		Category:    tool.CategoryWrite,
		SideEffect:  true,
		MutatesFS:   true,
		DefaultTier: RiskL2Critical,
	}
}

func (t *v2DangerousWriteTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "v2_write_file",
		Description: "dangerous write",
		Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{"path": map[string]any{"type": "string"}},
		},
	}
}

func (t *v2DangerousWriteTool) Execute(_ context.Context, arg string) (string, error) {
	return "written:" + arg, nil
}

func TestV2DynamicActorApprovalPassthroughAndCascadePreempt(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	b := st.Bundle()

	board := multiagent.NewTaskBoard(b.TaskBoard)
	mb := multiagent.NewMailbox(b.Mailbox)

	// 创建依赖任务：t1 -> t2
	_ = board.CreateTask(ctx, &store.BoardTaskRecord{ID: "t1", RootRunID: "root-1", Title: "scan"})
	_ = board.CreateTask(ctx, &store.BoardTaskRecord{ID: "t2", RootRunID: "root-1", Title: "patch", Deps: []string{"t1"}})

	var oaiTurn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := oaiTurn.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_w1\",\"function\":{\"name\":\"v2_write_file\",\"arguments\":\"{\\\"path\\\":\\\"a.go\\\"}\"}}]}}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"patch-done\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	var capturedActor multiagent.ActorContext
	topHandler := InteractionFuncs{
		OnConfirmTool: func(cCtx context.Context, call ToolCall) (bool, string) {
			if ac, ok := multiagent.ActorContextFrom(cCtx); ok {
				capturedActor = ac
			}
			return true, "approved by top"
		},
	}

	chPatch := mb.Subscribe("coder-actor")
	defer mb.Unsubscribe("coder-actor")

	coord := multiagent.NewCoordinator("root-1", board, mb, nil, func(aCtx context.Context, spec multiagent.SpawnSpec, m *multiagent.Mailbox, tb *multiagent.TaskBoard) (string, error) {
		switch spec.AgentID {
		case "research-actor":
			if err := tb.ClaimTask(aCtx, "t1", spec.AgentID, 1); err != nil {
				return "", err
			}
			if err := tb.CompleteTask(aCtx, "t1", "found-issue"); err != nil {
				return "", err
			}
			_ = m.Send(aCtx, &store.AgentMessageRecord{
				RootRunID: "root-1", FromAgent: spec.AgentID, ToAgent: "coder-actor", Kind: "handoff", Payload: "t1-ready",
			})
			return "scan-ok", nil

		case "coder-actor":
			select {
			case msg := <-chPatch:
				_ = m.Ack(aCtx, msg.ID)
			case <-aCtx.Done():
				return "", aCtx.Err()
			}
			ready, err := tb.ListReadyTasks(aCtx, "root-1")
			if err != nil || len(ready) != 1 || ready[0].ID != "t2" {
				return "", fmt.Errorf("expected t2 ready, got %+v err=%v", ready, err)
			}
			if err := tb.ClaimTask(aCtx, "t2", spec.AgentID, 1); err != nil {
				return "", err
			}
			subAg, err := New(
				WithModel("gpt-5"),
				WithProviders(provider.NewOpenAI(provider.OpenAIConfig{BaseURL: srv.URL, APIKey: "k"})),
				WithPermissionMode(PermissionAsk),
				WithInteraction(topHandler),
				WithTools(&v2DangerousWriteTool{}),
			)
			if err != nil {
				return "", err
			}
			defer subAg.Close()
			out, err := subAg.Run(aCtx, "apply patch")
			if err != nil {
				return "", err
			}
			_ = tb.CompleteTask(aCtx, "t2", out)
			return out, nil

		default: // long-running actor to test cascade preempt
			<-aCtx.Done()
			return "", aCtx.Err()
		}
	})

	_, _ = coord.Spawn(ctx, multiagent.SpawnSpec{AgentID: "research-actor", Role: "researcher", ParentRunID: "root-1"})
	_, _ = coord.Spawn(ctx, multiagent.SpawnSpec{AgentID: "coder-actor", Role: "coder", ParentRunID: "root-1"})
	_, _ = coord.Spawn(ctx, multiagent.SpawnSpec{AgentID: "watcher-actor", Role: "auditor", ParentRunID: "root-1"})

	// 等待 coder-actor 完成任务后，触发级联抢占中止 watcher-actor
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		t2, err := b.TaskBoard.GetTask(ctx, "t2")
		if err == nil && t2.Status == store.BoardTaskStatusDone {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	coord.PreemptAll()

	results := coord.WaitAll(ctx)
	if results["research-actor"].Status != "done" || results["coder-actor"].Output != "patch-done" {
		t.Fatalf("unexpected actor results: %+v", results)
	}
	if results["watcher-actor"].Status != "cancelled" {
		t.Fatalf("expected watcher-actor cancelled by PreemptAll, got %+v", results["watcher-actor"])
	}
	if capturedActor.AgentID != "coder-actor" || capturedActor.Role != "coder" || capturedActor.ParentRunID != "root-1" {
		t.Fatalf("expected approval passthrough actor metadata, got %+v", capturedActor)
	}
}
