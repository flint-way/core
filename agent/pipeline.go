package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/flint-way/core/agent/observability"
	"github.com/flint-way/core/multiagent"
	"github.com/flint-way/core/tool"
)

type PipelineNode = multiagent.PipelineNode
type PipelineNodeResult = multiagent.PipelineNodeResult
type PipelineResult = multiagent.PipelineResult

var (
	validatePipelineDAG = multiagent.ValidatePipelineDAG
	renderPipelineTask  = multiagent.RenderPipelineTask
	reviewPassed        = multiagent.ReviewPassed
)

func (a *Agent) getSubAgentTool(role string) (*SubAgentTool, error) {
	if a.registry == nil {
		return nil, fmt.Errorf("Agent 工具注册表未初始化")
	}
	t, err := a.registry.GetTool(role)
	if err != nil {
		return nil, fmt.Errorf("未找到角色工具 %q（请先调用 EnableMultiAgent）", role)
	}
	st, ok := t.(*SubAgentTool)
	if !ok {
		return nil, fmt.Errorf("工具 %q 不是 SubAgentTool", role)
	}
	return st, nil
}

func (a *Agent) runSubAgentTask(ctx context.Context, sub *SubAgentTool, task string) (string, error) {
	args, _ := json.Marshal(map[string]string{"task": task})
	return sub.Execute(ctx, string(args))
}

// RunPipeline 执行有向无环图（DAG）专家质检流水线，支持依赖输出传递与审稿打回自动返工。
func (a *Agent) RunPipeline(ctx context.Context, nodes []PipelineNode) (*PipelineResult, error) {
	res, err := multiagent.RunDAG(
		ctx,
		nodes,
		func(role string) error {
			_, err := a.getSubAgentTool(role)
			return err
		},
		func(runCtx context.Context, role, task string) (string, error) {
			worker, wErr := a.getSubAgentTool(role)
			if wErr != nil {
				return "", wErr
			}
			return a.runSubAgentTask(runCtx, worker, task)
		},
		func(ev observability.TraceEvent) {
			a.RecordTrace(ev)
		},
	)
	if err != nil && ctx.Err() != nil {
		return nil, a.wrapInterruptError(ctx.Err())
	}
	return res, err
}

// RunPipelineTool 将结构化 DAG 质检流水线暴露给主模型按需编排复杂任务。
type RunPipelineTool struct {
	parent *Agent
}

var _ tool.Tool = (*RunPipelineTool)(nil)

func (p *RunPipelineTool) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{Category: tool.CategoryControl, ReadOnly: true}
}

func (p *RunPipelineTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "run_pipeline",
		Description: "按有向无环图（DAG）并行编排多个专家子智能体（researcher/coder/reviewer），支持依赖传递（{{node_id}}）与审稿打回自动返工闭环。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"nodes": map[string]any{
					"type":        "array",
					"description": "DAG 节点列表",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"id":         map[string]any{"type": "string", "description": "节点唯一标识，如 r1 / c1"},
							"role":       map[string]any{"type": "string", "description": "执行专家角色名，如 researcher / coder / reviewer"},
							"task":       map[string]any{"type": "string", "description": "任务描述，可用 {{node_id}} 引用上游节点输出"},
							"depends_on": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "前置依赖节点 ID 列表"},
							"review_by":  map[string]any{"type": "string", "description": "可选审稿角色（如 reviewer），不通过则带意见自动返工"},
							"max_rework": map[string]any{"type": "integer", "description": "最大返工次数（默认 0，上限 2）"},
						},
						"required": []string{"id", "role", "task"},
					},
				},
			},
			"required": []string{"nodes"},
		},
	}
}

func (p *RunPipelineTool) Execute(ctx context.Context, argument string) (string, error) {
	var args struct {
		Nodes []PipelineNode `json:"nodes"`
	}
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	res, err := p.parent.RunPipeline(ctx, args.Nodes)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "流水线执行完成（总耗时 %dms，全部通过=%v）：\n", res.TotalDurationMs, res.AllPassed)
	for _, nr := range res.Nodes {
		fmt.Fprintf(&sb, "\n### 节点 %s (%s) — %s (%dms, 返工 %d 次)\n", nr.ID, nr.Role, nr.Status, nr.DurationMs, nr.ReworkRounds)
		if nr.Error != "" {
			fmt.Fprintf(&sb, "错误: %s\n", nr.Error)
		}
		if nr.Output != "" {
			sb.WriteString(observability.TruncLong(nr.Output, 3000))
			sb.WriteByte('\n')
		}
		if nr.ReviewOutput != "" {
			fmt.Fprintf(&sb, "\n**审稿意见**: %s\n", observability.TruncLong(nr.ReviewOutput, 1000))
		}
	}
	return sb.String(), nil
}
