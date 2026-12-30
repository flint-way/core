package agent

import (
	"fmt"
	"sync"
	"testing"
)

// riskyTools 并发读写无竞态/fatal（-race 覆盖）：SetRiskyTools 与
// risky/GetRiskyTools/EvaluateToolRisk 并发。
func TestRiskyToolsConcurrent(t *testing.T) {
	a := NewAgent()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if j%3 == 0 {
					a.SetRiskyTools(nil)
				} else {
					a.SetRiskyTools([]string{"write_file", fmt.Sprintf("tool_%d", i)})
				}
			}
		}(i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = a.risky("write_file")
				_ = a.GetRiskyTools()
				_ = a.EvaluateToolRisk(ToolCall{Function: Function{Name: "write_file", Arguments: "{}"}})
				_ = a.riskyToolsSnapshot()
			}
		}()
	}
	wg.Wait()
	a.SetRiskyTools([]string{"write_file"})
	if !a.risky("write_file") || a.risky("run_command") {
		t.Fatal("自定义集合语义错误")
	}
	a.SetRiskyTools(nil)
	if !a.risky("run_command") {
		t.Fatal("nil 应恢复默认集合")
	}
}

// 排队队列有界：狂灌 followup 不无界增长，淘汰计数可见，
// steer/preempt 优先保留。
func TestQueuedInputsBounded(t *testing.T) {
	a := NewAgent()
	for i := 0; i < maxQueuedInputs+100; i++ {
		a.Enqueue(EnqueueRequest{Message: fmt.Sprintf("followup %d", i), Mode: InputModeFollowUp})
	}
	if n := a.QueuedCount(); n != maxQueuedInputs {
		t.Fatalf("队列应封顶 %d，got %d", maxQueuedInputs, n)
	}
	if a.DroppedQueuedInputs() != 100 {
		t.Fatalf("淘汰计数应为 100，got %d", a.DroppedQueuedInputs())
	}
	// 最新项保留、最旧项被淘汰。
	items := a.ListQueuedInputs()
	if items[len(items)-1].Message != fmt.Sprintf("followup %d", maxQueuedInputs+99) {
		t.Fatalf("最新项应保留，got %q", items[len(items)-1].Message)
	}
}

// 子 agent 结果表有界 FIFO 淘汰。
func TestSubAgentResultsBounded(t *testing.T) {
	a := NewAgent()
	for i := 0; i < maxSubAgentResults+50; i++ {
		a.setSubAgentResult(fmt.Sprintf("sub-%d", i), SubAgentRunResult{ID: fmt.Sprintf("sub-%d", i), Status: "done"})
	}
	a.subAgentsMu.RLock()
	n := len(a.subAgents)
	a.subAgentsMu.RUnlock()
	if n != maxSubAgentResults {
		t.Fatalf("结果表应封顶 %d，got %d", maxSubAgentResults, n)
	}
	if _, ok := a.GetSubAgentResult("sub-0"); ok {
		t.Fatal("最旧结果应被淘汰")
	}
	if _, ok := a.GetSubAgentResult(fmt.Sprintf("sub-%d", maxSubAgentResults+49)); !ok {
		t.Fatal("最新结果应保留")
	}
}
