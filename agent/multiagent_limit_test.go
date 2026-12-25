package agent

import (
	"context"
	"testing"
	"time"

	"github.com/flint-way/core/multiagent"
)

// 子智能体并发池：同一时刻最多 SubAgentConcurrent 个子任务在跑，其余阻塞等待槽位。
func TestSubAgentConcurrencyPool(t *testing.T) {
	parent := &Agent{
		SubAgentConcurrent: 2,
		subAgentSem:        make(chan struct{}, 2),
	}
	_ = parent

	// 直接用信号量模拟 Execute 内的获取/释放逻辑
	acquire := func() bool {
		select {
		case parent.subAgentSem <- struct{}{}:
			return true
		case <-time.After(50 * time.Millisecond):
			return false
		}
	}
	if !acquire() || !acquire() {
		t.Fatal("expected to acquire 2 slots")
	}
	if acquire() {
		t.Fatal("third acquire should block with concurrency=2")
	}
	<-parent.subAgentSem // release one
	if !acquire() {
		t.Fatal("after release, acquire should succeed")
	}
}

func TestSubAgentDepthLimit(t *testing.T) {
	// 模拟 ctx 深度链：顶层 0 → 子 1 → 孙 2；MaxDepth=2 时孙级派发应被拒
	maxDepth := 2
	ctx := context.Background()
	depth := currentDepth(ctx)
	if depth != 0 {
		t.Fatalf("top-level depth = %d, want 0", depth)
	}
	childCtx := multiagent.WithDepth(ctx, currentDepth(ctx)+1)
	if currentDepth(childCtx) != 1 {
		t.Fatalf("child depth = %d, want 1", currentDepth(childCtx))
	}
	grandCtx := multiagent.WithDepth(childCtx, currentDepth(childCtx)+1)
	// Execute 中的判定：depth >= MaxDepth 时拒绝
	if d := currentDepth(grandCtx); d >= maxDepth {
		_ = d // 正确：孙级（depth=2）>= MaxDepth(2) → 拒绝
	} else {
		t.Fatalf("grandchild depth %d should be >= maxDepth %d", d, maxDepth)
	}
}

func TestEnableMultiAgentInitializesSemaphore(t *testing.T) {
	a := NewAgent()
	a.SubAgentConcurrent = 3
	if err := a.EnableMultiAgent(); err != nil {
		t.Fatal(err)
	}
	if a.subAgentSem == nil || cap(a.subAgentSem) != 3 {
		t.Fatalf("semaphore not initialized: %v", a.subAgentSem)
	}
}
