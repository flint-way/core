package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/flint-way/core/tool"
	"github.com/flint-way/core/types"
	"strings"
)

type TodoItem = types.TodoItem

// todoMarker 待办清单 system 注入消息的标记（upsert 时按此定位，保证历史前缀稳定）。
const todoMarker = "【当前任务待办清单】"

const maxTodoItems = 50

// TodoWriteTool 让模型维护一份跨轮持久的结构化待办清单。
//
// 与 update_steps 的区别：steps 面向"让用户看进度"，是一轮内 3-8 步的粗粒度展示；
// todo 面向"让模型自己记住还剩什么"，条目可跨多轮累积、拆分、完成，并在每轮推理前
// 以 system 提醒的形式回注上下文，避免长任务中途遗忘未完成事项。
type TodoWriteTool struct {
	agent *Agent
}

var _ tool.Tool = (*TodoWriteTool)(nil)

func (t *TodoWriteTool) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{Category: tool.CategoryControl, ReadOnly: true}
}

func (t *TodoWriteTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name: "todo_write",
		Description: "维护跨轮持久的任务待办清单。多步骤任务开始时用 write 一次性写入全部计划；" +
			"每完成一项立即再次调用 write 提交完整列表（已完成项标 completed，正在做的标 in_progress，最多 " +
			fmt.Sprint(maxTodoItems) + " 项）。清单会在后续每轮推理前自动提醒你，防止长任务中途遗漏。" +
			"用 action=read 可随时查看当前清单。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type":        "string",
					"enum":        []string{"write", "read"},
					"description": "write=用 todos 覆盖当前清单；read=返回当前清单（忽略 todos）",
				},
				"todos": map[string]any{
					"type":        "array",
					"description": "完整有序的待办列表（write 时必填，覆盖语义）",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"content": map[string]any{
								"type":        "string",
								"description": "待办内容（一句话，建议 ≤ 60 字）",
							},
							"status": map[string]any{
								"type":        "string",
								"enum":        []string{"pending", "in_progress", "completed"},
								"description": "状态；缺省 pending",
							},
						},
						"required": []string{"content"},
					},
				},
			},
			"required": []string{"action"},
		},
	}
}

func (t *TodoWriteTool) Execute(ctx context.Context, argument string) (string, error) {
	var args struct {
		Action string     `json:"action"`
		Todos  []TodoItem `json:"todos"`
	}
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	switch strings.ToLower(strings.TrimSpace(args.Action)) {
	case "read":
		items := t.agent.GetTodo()
		return formatTodoList(items), nil
	case "write":
		cleaned := make([]TodoItem, 0, len(args.Todos))
		for _, it := range args.Todos {
			content := strings.TrimSpace(it.Content)
			if content == "" {
				continue
			}
			status := it.Status
			switch status {
			case "pending", "in_progress", "completed":
			default:
				status = "pending"
			}
			cleaned = append(cleaned, TodoItem{Content: content, Status: status})
			if len(cleaned) >= maxTodoItems {
				break
			}
		}
		if t.agent != nil {
			t.agent.setTodo(cleaned)
		}
		return fmt.Sprintf("已更新待办清单（共 %d 项，进行中 %d，已完成 %d）",
			len(cleaned), countTodoByStatus(cleaned, "in_progress"), countTodoByStatus(cleaned, "completed")), nil
	default:
		return "", fmt.Errorf("action 必须为 write 或 read")
	}
}

func countTodoByStatus(items []TodoItem, status string) int {
	n := 0
	for _, it := range items {
		if it.Status == status {
			n++
		}
	}
	return n
}

// formatTodoList 把清单渲染成模型可读文本（read 动作返回；无条目时明确说明）。
func formatTodoList(items []TodoItem) string {
	if len(items) == 0 {
		return "当前待办清单为空。"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "当前待办清单（共 %d 项）：\n", len(items))
	for i, it := range items {
		fmt.Fprintf(&b, "%d. [%s] %s\n", i+1, it.Status, it.Content)
	}
	return b.String()
}

// NewTodoWriteTool 构造待办清单工具。
func NewTodoWriteTool(ag *Agent) *TodoWriteTool {
	return &TodoWriteTool{agent: ag}
}
