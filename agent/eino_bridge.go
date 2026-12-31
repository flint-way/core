//go:build eino

// 本文件是 eino 可选适配层（build tag `eino`，默认不编译）：
// eino 类型只出现在本层导出签名中，core 主干（Tool 接口、Agent 循环、
// provider、mcp）零 eino 渗透。默认构建不链接 eino 及其传递依赖
// （sonic/gonja/jsonschema 等），wasm 与原生二进制均受益；需要
// Eino 编排互操作时以 -tags eino 构建，签名与行为不变。

package agent

// Eino 桥接层：把 core 的特色运行时接到 Eino（CloudWeGo）通用层。
//
// 架构定位（refactor/eino）：
//   - 通用层归 Eino：ReAct 编排与抢占驱动（见下）；三家模型驱动是
//     provider 包的自研薄 HTTP 适配层（零厂商 SDK），经本文件桥接；
//     MCP 工具发现/调用（mcp 包经 eino-ext tool/mcp）、工具定义与调用
//     适配（tool 包）、ReAct 编排组件（adk.ChatModelAgent）、
//     抢占驱动（adk.TurnLoop WithPreempt）。
//   - 特色层保留 core：主人抢占队列语义、四级风控+事务沙箱、
//     DurableRun、SQLite+FTS5 记忆、eval/replay、稳定前缀编译器、
//     Actor+TaskBoard 持久化协同、主动唤醒（proactive 包）。
//
// 本文件提供：
//   - EinoChatModel：core provider.Provider -> Eino model.ToolCallingChatModel
//   - EinoTools：core 已注册工具 -> Eino InvokableTool 列表
//   - NewEinoChatModelAgent：以 Eino adk.ChatModelAgent 为 ReAct 引擎的
//     等价 Agent（供多 agent 编排 / AgentTool 委派使用）
//   - EinoTurnLoop：以 Eino TurnLoop 原生抢占驱动 core QueuedInput 的
//     事件循环，主人抢占映射到 WithPreempt 安全点取消

import (
	"context"
	"io"
	"sort"
	"strings"
	"sync"

	"github.com/cloudwego/eino/adk"
	einomodel "github.com/cloudwego/eino/components/model"
	einotool "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"

	"github.com/flint-way/core/provider"
	"github.com/flint-way/core/tool"
	"github.com/flint-way/core/types"
)

// einoProviderModel 把 core provider.Provider 适配为 Eino ToolCallingChatModel。
type einoProviderModel struct {
	prov  provider.Provider
	model string
	tools []*schema.ToolInfo
}

// EinoChatModel 返回当前 Agent 模型对应的 Eino ChatModel 适配器。
// 优先用已注册 Provider 解析；未注册时回退 OpenAI 兼容网关（Eino 驱动）。
func (a *Agent) EinoChatModel() einomodel.ToolCallingChatModel {
	if a.providers != nil {
		if prov, resolved, err := a.providers.Resolve(a.Model); err == nil {
			return &einoProviderModel{prov: prov, model: resolved}
		}
	}
	return &einoProviderModel{
		prov: provider.NewOpenAI(provider.OpenAIConfig{
			BaseURL:    a.BaseUrl,
			APIKey:     a.ApiKey,
			HTTPClient: a.httpClient(),
		}),
		model: a.Model,
	}
}

func (m *einoProviderModel) WithTools(tools []*schema.ToolInfo) (einomodel.ToolCallingChatModel, error) {
	cp := *m
	cp.tools = tools
	return &cp, nil
}

func (m *einoProviderModel) toRequest(input []*schema.Message) *provider.Request {
	req := provider.NewRequest(m.model) // HistoryCacheIndex=-1：Eino 桥不打滚动断点
	for _, msg := range input {
		if msg.Role == schema.System {
			req.SystemBlocks = append(req.SystemBlocks, provider.SystemBlock{Text: msg.Content})
			continue
		}
		req.Messages = append(req.Messages, schemaToCoreMessage(msg))
	}
	for _, t := range m.tools {
		if def, _, err := tool.EinoToolInfoToDefinition(t); err == nil {
			req.Tools = append(req.Tools, def)
		}
	}
	// 工具顺序固定，与注册/传入顺序无关，保证前缀逐字稳定。
	sort.SliceStable(req.Tools, func(i, j int) bool { return req.Tools[i].Name < req.Tools[j].Name })
	return req
}

func (m *einoProviderModel) Generate(ctx context.Context, input []*schema.Message, _ ...einomodel.Option) (*schema.Message, error) {
	resp, err := m.prov.Complete(ctx, m.toRequest(input))
	if err != nil {
		return nil, err
	}
	out := coreToSchemaMessage(resp.Message)
	out.ResponseMeta = &schema.ResponseMeta{Usage: &schema.TokenUsage{
		PromptTokens:     resp.Usage.PromptTokens,
		CompletionTokens: resp.Usage.CompletionTokens,
		TotalTokens:      resp.Usage.TotalTokens,
		PromptTokenDetails: schema.PromptTokenDetails{
			CachedTokens:     resp.Usage.CachedTokens,
			CacheWriteTokens: resp.Usage.CacheCreationTokens,
		},
	}}
	return out, nil
}

func (m *einoProviderModel) Stream(ctx context.Context, input []*schema.Message, _ ...einomodel.Option) (*schema.StreamReader[*schema.Message], error) {
	st, err := m.prov.Stream(ctx, m.toRequest(input))
	if err != nil {
		return nil, err
	}
	sr, sw := schema.Pipe[*schema.Message](16)
	go func() {
		defer st.Close()
		defer sw.Close()
		for {
			ev, err := st.Next()
			if err != nil {
				if err != io.EOF {
					sw.Send(nil, err)
				}
				return
			}
			if ev == nil {
				continue
			}
			msg := &schema.Message{Role: schema.Assistant}
			switch ev.Type {
			case provider.EventTextDelta:
				msg.Content = ev.Text
			case provider.EventReasoningDelta:
				msg.ReasoningContent = ev.Reasoning
			case provider.EventReasoningSig:
				msg.Extra = map[string]any{"_eino_claude_thinking_signature": ev.ReasoningSig}
			case provider.EventToolCallDelta:
				if ev.ToolCall != nil {
					msg.ToolCalls = []schema.ToolCall{{
						Index: &ev.ToolCall.Index,
						ID:    ev.ToolCall.ID,
						Type:  "function",
						Function: schema.FunctionCall{
							Name:      ev.ToolCall.Name,
							Arguments: ev.ToolCall.Arguments,
						},
					}}
				}
			case provider.EventUsage:
				if ev.Usage != nil {
					msg.ResponseMeta = &schema.ResponseMeta{Usage: &schema.TokenUsage{
						PromptTokens:     ev.Usage.PromptTokens,
						CompletionTokens: ev.Usage.CompletionTokens,
						TotalTokens:      ev.Usage.TotalTokens,
						PromptTokenDetails: schema.PromptTokenDetails{
							CachedTokens:     ev.Usage.CachedTokens,
							CacheWriteTokens: ev.Usage.CacheCreationTokens,
						},
					}}
				}
			case provider.EventDone:
				continue
			}
			if closed := sw.Send(msg, nil); closed {
				return
			}
		}
	}()
	return sr, nil
}

func coreToSchemaMessage(m types.Message) *schema.Message {
	out := &schema.Message{
		Role:             schema.RoleType(m.Role),
		Content:          m.Message,
		ReasoningContent: m.Reasoning,
		ToolCallID:       m.ToolCallID,
	}
	if m.ReasoningSig != "" {
		out.Extra = map[string]any{"_eino_claude_thinking_signature": m.ReasoningSig}
	}
	for i, tc := range m.ToolCalls {
		idx := i
		out.ToolCalls = append(out.ToolCalls, schema.ToolCall{
			Index: &idx,
			ID:    tc.ID,
			Type:  tc.Type,
			Function: schema.FunctionCall{
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			},
		})
	}
	return out
}

func schemaToCoreMessage(m *schema.Message) types.Message {
	out := types.Message{
		Role:       string(m.Role),
		Message:    m.Content,
		Reasoning:  m.ReasoningContent,
		ToolCallID: m.ToolCallID,
	}
	if m.Extra != nil {
		if sig, ok := m.Extra["_eino_claude_thinking_signature"].(string); ok {
			out.ReasoningSig = sig
		}
	}
	for _, tc := range m.ToolCalls {
		out.ToolCalls = append(out.ToolCalls, types.ToolCall{
			ID:   tc.ID,
			Type: tc.Type,
			Function: types.Function{
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			},
		})
	}
	return out
}

// EinoTools 返回当前 Agent 已注册工具的 Eino InvokableTool 适配列表（按名排序）。
func (a *Agent) EinoTools() []einotool.BaseTool {
	all := a.registry.GetAllTools()
	names := make([]string, 0, len(all))
	for name := range all {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]einotool.BaseTool, 0, len(names))
	for _, name := range names {
		if et, err := tool.ToEinoTool(all[name]); err == nil {
			out = append(out, et)
		}
	}
	return out
}

// NewEinoChatModelAgent 构造以 Eino adk.ChatModelAgent 为 ReAct 引擎的 Agent，
// 模型与工具来自当前 core Agent。供多 agent 编排（AgentTool 委派、Graph）使用；
// core 自有 Run 路径的特色语义（抢占队列、风控、预算）不在此引擎内重复实现。
func (a *Agent) NewEinoChatModelAgent(ctx context.Context, name, description string) (*adk.ChatModelAgent, error) {
	instruction := ""
	if len(a.Messages) > 0 && a.Messages[0].Role == "system" {
		instruction = a.Messages[0].Message
	}
	maxIter := int(a.MaxStep)
	if maxIter <= 0 {
		maxIter = 1000
	}
	return adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Name:        name,
		Description: description,
		Instruction: instruction,
		Model:       a.EinoChatModel(),
		ToolsConfig: adk.ToolsConfig{
			ToolsNodeConfig: compose.ToolsNodeConfig{Tools: a.EinoTools()},
		},
		MaxIterations: maxIter,
	})
}

// EinoTurnLoop 以 Eino adk.TurnLoop 原生抢占驱动 core 的 QueuedInput 队列。
// 主人抢占映射：Preempt -> Push(WithPreempt(AfterToolCalls))，写工具执行中
// 不中断、流式生成在安全点取消，与 core 现有抢占语义对齐；普通输入排队
// 在当前 turn 结束后消费（follow-up）。
type EinoTurnLoop struct {
	agent *Agent
	loop  *adk.TurnLoop[QueuedInput, *schema.Message]

	mu      sync.Mutex
	outputs []string
	onEvent func(string)
}

// NewEinoTurnLoop 创建 TurnLoop 驱动器。onEvent 可选，接收每轮最终文本。
func (a *Agent) NewEinoTurnLoop(onEvent func(string)) *EinoTurnLoop {
	etl := &EinoTurnLoop{agent: a, onEvent: onEvent}
	etl.loop = adk.NewTurnLoop(adk.TurnLoopConfig[QueuedInput, *schema.Message]{
		GenInput: func(_ context.Context, _ *adk.TurnLoop[QueuedInput, *schema.Message], items []QueuedInput) (*adk.GenInputResult[QueuedInput, *schema.Message], error) {
			msgs := make([]*schema.Message, 0, len(items))
			for _, it := range items {
				msgs = append(msgs, schema.UserMessage(it.Message))
			}
			return &adk.GenInputResult[QueuedInput, *schema.Message]{
				Input:    &adk.AgentInput{Messages: msgs, EnableStreaming: true},
				Consumed: items,
			}, nil
		},
		PrepareAgent: func(ctx context.Context, _ *adk.TurnLoop[QueuedInput, *schema.Message], _ []QueuedInput) (adk.Agent, error) {
			return a.NewEinoChatModelAgent(ctx, "flintway", "flint-way core agent (Eino engine)")
		},
		OnAgentEvents: func(_ context.Context, _ *adk.TurnContext[QueuedInput, *schema.Message], events *adk.AsyncIterator[*adk.AgentEvent]) error {
			var sb strings.Builder
			for {
				ev, ok := events.Next()
				if !ok {
					break
				}
				if ev == nil || ev.Output == nil || ev.Output.MessageOutput == nil {
					continue
				}
				mo := ev.Output.MessageOutput
				if mo.IsStreaming && mo.MessageStream != nil {
					for {
						chunk, err := mo.MessageStream.Recv()
						if err != nil {
							break
						}
						if chunk != nil {
							sb.WriteString(chunk.Content)
						}
					}
				} else if mo.Message != nil {
					sb.WriteString(mo.Message.Content)
				}
			}
			if sb.Len() > 0 {
				etl.mu.Lock()
				etl.outputs = append(etl.outputs, sb.String())
				etl.mu.Unlock()
				if etl.onEvent != nil {
					etl.onEvent(sb.String())
				}
			}
			return nil
		},
	})
	return etl
}

// Run 启动事件循环（阻塞至 ctx 取消或 Stop）。
func (l *EinoTurnLoop) Run(ctx context.Context) { l.loop.Run(ctx) }

// Push 排队一条输入，当前 turn 结束后消费。
func (l *EinoTurnLoop) Push(msg string) bool {
	ok, _ := l.loop.Push(QueuedInput{Mode: InputModeFollowUp, Message: msg})
	return ok
}

// Preempt 主人抢占：原子入队并在工具安全点取消当前 turn，随后以新输入开新轮。
func (l *EinoTurnLoop) Preempt(msg string) bool {
	ok, _ := l.loop.Push(
		QueuedInput{Mode: InputModePreempt, Message: msg},
		adk.WithPreempt[QueuedInput, *schema.Message](adk.AfterToolCalls),
	)
	return ok
}

// Stop 停止事件循环。
func (l *EinoTurnLoop) Stop() { l.loop.Stop() }

// Outputs 返回已完成 turn 的最终文本快照。
func (l *EinoTurnLoop) Outputs() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.outputs...)
}
