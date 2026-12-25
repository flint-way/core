package multiagent

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/flint-way/core/store"
	"github.com/flint-way/core/store/mem"
)

func TestRoleRegistryExtensible(t *testing.T) {
	reg := NewRoleRegistry()
	if _, ok := reg.Get("coordinator"); !ok {
		t.Fatal("expected built-in coordinator role")
	}
	reg.Register(RoleSpec{
		Name:        "security_expert",
		Description: "custom auditor",
		UseWorktree: true,
	})
	sp, ok := reg.Get("security_expert")
	if !ok || !sp.UseWorktree {
		t.Fatalf("expected custom role security_expert, got %+v ok=%v", sp, ok)
	}
}

func TestTaskBoardReadyDepsAndConcurrentClaim(t *testing.T) {
	ctx := context.Background()
	b := mem.NewBundle()
	board := NewTaskBoard(b.TaskBoard)

	_ = board.CreateTask(ctx, &store.BoardTaskRecord{ID: "t1", RootRunID: "r1", Title: "research"})
	_ = board.CreateTask(ctx, &store.BoardTaskRecord{ID: "t2", RootRunID: "r1", Title: "code", Deps: []string{"t1"}})

	ready1, err := board.ListReadyTasks(ctx, "r1")
	if err != nil || len(ready1) != 1 || ready1[0].ID != "t1" {
		t.Fatalf("expected only t1 ready, got %+v err=%v", ready1, err)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	winners := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if err := board.ClaimTask(ctx, "t1", "agent", 1); err == nil {
				mu.Lock()
				winners++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if winners != 1 {
		t.Fatalf("expected 1 winner, got %d", winners)
	}

	if err := board.CompleteTask(ctx, "t1", "findings"); err != nil {
		t.Fatal(err)
	}
	ready2, err := board.ListReadyTasks(ctx, "r1")
	if err != nil || len(ready2) != 1 || ready2[0].ID != "t2" {
		t.Fatalf("expected t2 ready after t1 done, got %+v err=%v", ready2, err)
	}
}

func TestMailboxReactiveAndCoordinatorPreempt(t *testing.T) {
	ctx := context.Background()
	b := mem.NewBundle()
	board := NewTaskBoard(b.TaskBoard)
	mb := NewMailbox(b.Mailbox)

	ch := mb.Subscribe("coder-1")
	defer mb.Unsubscribe("coder-1")

	coord := NewCoordinator("r1", board, mb, nil, func(aCtx context.Context, spec SpawnSpec, m *Mailbox, _ *TaskBoard) (string, error) {
		ac, ok := ActorContextFrom(aCtx)
		if !ok || ac.AgentID != spec.AgentID {
			return "", errors.New("missing actor context")
		}
		if spec.AgentID == "coder-1" {
			select {
			case msg := <-ch:
				_ = m.Ack(aCtx, msg.ID)
				return "received:" + msg.Payload, nil
			case <-aCtx.Done():
				return "", aCtx.Err()
			}
		}
		// blocker-1 模拟长任务等待抢占
		<-aCtx.Done()
		return "", aCtx.Err()
	})

	if _, err := coord.Spawn(ctx, SpawnSpec{AgentID: "coder-1", Role: "coder", ParentRunID: "r1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := coord.Spawn(ctx, SpawnSpec{AgentID: "blocker-1", Role: "researcher", ParentRunID: "r1"}); err != nil {
		t.Fatal(err)
	}

	if err := coord.SendMessage(ctx, "coordinator", "coder-1", "task_hint", "start-now"); err != nil {
		t.Fatal(err)
	}

	// 稍等 coder-1 收到消息后再 PreemptAll 中止 blocker-1
	time.Sleep(40 * time.Millisecond)
	coord.PreemptAll()

	results := coord.WaitAll(ctx)
	if results["coder-1"].Status != "done" || results["coder-1"].Output != "received:start-now" {
		t.Fatalf("unexpected coder-1 result: %+v", results["coder-1"])
	}
	if results["blocker-1"].Status != "cancelled" {
		t.Fatalf("expected blocker-1 cancelled on PreemptAll, got %+v", results["blocker-1"])
	}
}
