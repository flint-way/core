package multiagent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/flint-way/core/agent/observability"
)

const (
	MaxPipelineNodeOutputBytes = 6000
	MaxPipelineReworkCap       = 2
)

// PipelineNode 定义 DAG 质检流水线中的单个专家节点。
type PipelineNode struct {
	ID        string   `json:"id"`
	Role      string   `json:"role"`
	Task      string   `json:"task"`
	DependsOn []string `json:"depends_on,omitempty"`
	ReviewBy  string   `json:"review_by,omitempty"`
	MaxRework int      `json:"max_rework,omitempty"`
}

// PipelineNodeResult 记录流水线单个节点的执行、审稿与返工结果。
type PipelineNodeResult struct {
	ID           string `json:"id"`
	Role         string `json:"role"`
	Output       string `json:"output,omitempty"`
	ReviewOutput string `json:"review_output,omitempty"`
	ReworkRounds int    `json:"rework_rounds"`
	Status       string `json:"status"`
	DurationMs   int64  `json:"duration_ms"`
	Error        string `json:"error,omitempty"`
}

// PipelineResult 汇总整条 DAG 流水线的执行结果。
type PipelineResult struct {
	Nodes           []PipelineNodeResult `json:"nodes"`
	TotalDurationMs int64                `json:"total_duration_ms"`
	AllPassed       bool                 `json:"all_passed"`
}

// NodeRunner 抽象单个角色节点的执行器（依赖反转：由 core/agent 注入实际子智能体执行函数）。
type NodeRunner func(ctx context.Context, role, task string) (string, error)

// RoleValidator 校验角色名是否已注册可用。
type RoleValidator func(role string) error

// TraceRecorder 可选轨迹记录回调。
type TraceRecorder func(ev observability.TraceEvent)

// ValidatePipelineDAG 使用 Kahn 拓扑排序校验流水线节点合法性与无环性。
func ValidatePipelineDAG(nodes []PipelineNode) error {
	if len(nodes) == 0 {
		return fmt.Errorf("流水线 nodes 不能为空")
	}
	byID := make(map[string]PipelineNode, len(nodes))
	inDegree := make(map[string]int, len(nodes))
	adj := make(map[string][]string, len(nodes))

	for _, n := range nodes {
		id := strings.TrimSpace(n.ID)
		if id == "" {
			return fmt.Errorf("节点 id 不能为空")
		}
		if _, dup := byID[id]; dup {
			return fmt.Errorf("存在重复节点 id: %s", id)
		}
		if strings.TrimSpace(n.Role) == "" {
			return fmt.Errorf("节点 %s 的 role 不能为空", id)
		}
		if strings.TrimSpace(n.Task) == "" {
			return fmt.Errorf("节点 %s 的 task 不能为空", id)
		}
		byID[id] = n
		inDegree[id] = 0
	}

	for _, n := range nodes {
		for _, dep := range n.DependsOn {
			if _, ok := byID[dep]; !ok {
				return fmt.Errorf("节点 %s 依赖了不存在的节点 %s", n.ID, dep)
			}
			if dep == n.ID {
				return fmt.Errorf("检测到循环依赖: 节点 %s 自依赖", n.ID)
			}
			adj[dep] = append(adj[dep], n.ID)
			inDegree[n.ID]++
		}
	}

	var queue []string
	for _, n := range nodes {
		if inDegree[n.ID] == 0 {
			queue = append(queue, n.ID)
		}
	}
	visited := 0
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		visited++
		for _, next := range adj[cur] {
			inDegree[next]--
			if inDegree[next] == 0 {
				queue = append(queue, next)
			}
		}
	}
	if visited != len(nodes) {
		return fmt.Errorf("检测到循环依赖：请确保流水线为有向无环图 (DAG)")
	}
	return nil
}

// RenderPipelineTask 将 {{dep_id}} 占位符替换为上游节点输出。
func RenderPipelineTask(tpl string, outputs map[string]string) string {
	out := tpl
	for id, val := range outputs {
		placeholder := "{{" + id + "}}"
		if strings.Contains(out, placeholder) {
			out = strings.ReplaceAll(out, placeholder, observability.TruncLong(val, MaxPipelineNodeOutputBytes))
		}
	}
	return out
}

// ReviewPassed 判断审稿输出是否通过。
func ReviewPassed(text string) bool {
	up := strings.ToUpper(text)
	if strings.Contains(up, "[REJECT]") || strings.Contains(up, "[FAIL]") {
		return false
	}
	if strings.Contains(up, "[PASS]") {
		return true
	}
	trimmed := strings.TrimSpace(text)
	return trimmed != "" && !strings.Contains(trimmed, "不通过")
}

// RunDAG 执行已校验的 DAG 质检流水线（支持并行就绪节点、依赖传递与审稿打回返工）。
func RunDAG(ctx context.Context, nodes []PipelineNode, validateRole RoleValidator, runNode NodeRunner, recordTrace TraceRecorder) (*PipelineResult, error) {
	if err := ValidatePipelineDAG(nodes); err != nil {
		return nil, err
	}
	if validateRole != nil {
		for _, n := range nodes {
			if err := validateRole(n.Role); err != nil {
				return nil, err
			}
			if strings.TrimSpace(n.ReviewBy) != "" {
				if err := validateRole(n.ReviewBy); err != nil {
					return nil, err
				}
			}
		}
	}

	pipelineStart := time.Now()
	results := make(map[string]PipelineNodeResult, len(nodes))
	outputs := make(map[string]string, len(nodes))
	var resMu sync.Mutex

	emitTrace := func(ev observability.TraceEvent) {
		if recordTrace != nil {
			recordTrace(ev)
		}
	}

	for len(results) < len(nodes) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		var ready []PipelineNode
		resMu.Lock()
		for _, n := range nodes {
			if _, done := results[n.ID]; done {
				continue
			}
			allDepsDone := true
			for _, dep := range n.DependsOn {
				if _, ok := results[dep]; !ok {
					allDepsDone = false
					break
				}
			}
			if allDepsDone {
				ready = append(ready, n)
			}
		}
		resMu.Unlock()

		if len(ready) == 0 {
			return nil, fmt.Errorf("流水线调度异常：无可执行节点")
		}

		var wg sync.WaitGroup
		for _, node := range ready {
			wg.Add(1)
			go func(n PipelineNode) {
				defer wg.Done()
				nodeStart := time.Now()

				var failedDeps []string
				resMu.Lock()
				depOutputs := make(map[string]string, len(n.DependsOn))
				for _, dep := range n.DependsOn {
					dr := results[dep]
					if dr.Status != "ok" {
						failedDeps = append(failedDeps, dep)
					} else {
						depOutputs[dep] = outputs[dep]
					}
				}
				resMu.Unlock()

				if len(failedDeps) > 0 {
					nr := PipelineNodeResult{
						ID:         n.ID,
						Role:       n.Role,
						Status:     "failed",
						DurationMs: time.Since(nodeStart).Milliseconds(),
						Error:      fmt.Sprintf("上游依赖失败: %s", strings.Join(failedDeps, ", ")),
					}
					resMu.Lock()
					results[n.ID] = nr
					resMu.Unlock()
					emitTrace(observability.TraceEvent{Type: "pipeline_node_completed", Tool: n.Role, Status: "skipped", Detail: n.ID + ": " + nr.Error})
					return
				}

				baseTask := RenderPipelineTask(n.Task, depOutputs)
				out, err := runNode(ctx, n.Role, baseTask)
				if err != nil {
					nr := PipelineNodeResult{
						ID:         n.ID,
						Role:       n.Role,
						Status:     "failed",
						DurationMs: time.Since(nodeStart).Milliseconds(),
						Error:      err.Error(),
					}
					resMu.Lock()
					results[n.ID] = nr
					resMu.Unlock()
					emitTrace(observability.TraceEvent{Type: "pipeline_node_completed", Tool: n.Role, DurationMs: nr.DurationMs, Status: "error", Detail: n.ID + ": " + err.Error()})
					return
				}

				var reviewOut string
				reworkRounds := 0
				finalStatus := "ok"
				var finalErr string

				if strings.TrimSpace(n.ReviewBy) != "" {
					maxRework := n.MaxRework
					if maxRework < 0 {
						maxRework = 0
					}
					if maxRework > MaxPipelineReworkCap {
						maxRework = MaxPipelineReworkCap
					}

					for round := 0; ; round++ {
						reviewPrompt := fmt.Sprintf(
							"请严格验收以下任务产出。\n【原始任务】\n%s\n\n【当前产出】\n%s\n\n请在回复第一行明确标注 `[PASS]`（通过）或 `[REJECT]`（不通过并列出具体修改意见）。",
							observability.TruncLong(baseTask, 2000),
							observability.TruncLong(out, MaxPipelineNodeOutputBytes),
						)
						rOut, rErr := runNode(ctx, n.ReviewBy, reviewPrompt)
						if rErr != nil {
							finalStatus = "failed"
							finalErr = fmt.Sprintf("审稿节点 %s 执行失败: %v", n.ReviewBy, rErr)
							break
						}
						reviewOut = rOut
						if ReviewPassed(rOut) {
							break
						}
						if round >= maxRework {
							finalStatus = "failed"
							finalErr = fmt.Sprintf("审稿未通过（已达最大返工次数 %d）", maxRework)
							break
						}
						reworkRounds++
						reworkPrompt := fmt.Sprintf(
							"%s\n\n【上一版产出】\n%s\n\n【审稿打回意见（第 %d 轮返工）】\n%s\n\n请严格根据审稿意见修正并输出完整结果。",
							baseTask,
							observability.TruncLong(out, 3000),
							reworkRounds,
							observability.TruncLong(rOut, 3000),
						)
						newOut, wErr := runNode(ctx, n.Role, reworkPrompt)
						if wErr != nil {
							finalStatus = "failed"
							finalErr = fmt.Sprintf("第 %d 轮返工执行失败: %v", reworkRounds, wErr)
							break
						}
						out = newOut
					}
				}

				nr := PipelineNodeResult{
					ID:           n.ID,
					Role:         n.Role,
					Output:       out,
					ReviewOutput: reviewOut,
					ReworkRounds: reworkRounds,
					Status:       finalStatus,
					DurationMs:   time.Since(nodeStart).Milliseconds(),
					Error:        finalErr,
				}
				resMu.Lock()
				results[n.ID] = nr
				if finalStatus == "ok" {
					outputs[n.ID] = out
				}
				resMu.Unlock()
				emitTrace(observability.TraceEvent{
					Type:       "pipeline_node_completed",
					Tool:       n.Role,
					DurationMs: nr.DurationMs,
					Status:     finalStatus,
					Detail:     fmt.Sprintf("node=%s rework=%d", n.ID, reworkRounds),
				})
			}(node)
		}
		wg.Wait()
	}

	ordered := make([]PipelineNodeResult, 0, len(nodes))
	allPassed := true
	for _, n := range nodes {
		r := results[n.ID]
		if r.Status != "ok" {
			allPassed = false
		}
		ordered = append(ordered, r)
	}

	return &PipelineResult{
		Nodes:           ordered,
		TotalDurationMs: time.Since(pipelineStart).Milliseconds(),
		AllPassed:       allPassed,
	}, nil
}
