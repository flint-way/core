package agent

import "context"

// RunRequest 描述一次 Agent.Run / RunStream 调用的请求上下文。
type RunRequest struct {
	Input       string
	Attachments []Attachment
	OnChunk     func(string)
	Metadata    map[string]any
}

// RunResult 描述一次 Agent.Run / RunStream 调用的返回结果。
type RunResult struct {
	Output string
}

// RunNext 表示 RunMiddleware 链的下一跳。
type RunNext func(ctx context.Context, req *RunRequest) (*RunResult, error)

// RunMiddleware 拦截一次完整的 Run / RunStream 执行生命周期（洋葱模型）。
type RunMiddleware func(next RunNext) RunNext

// ModelRequest 描述一次大模型推理请求的参数上下文。
type ModelRequest struct {
	Model        string
	Messages     []Message
	DisableTools bool
	OnChunk      func(string)
	Metadata     map[string]any
}

// ModelResponse 描述一次大模型推理调用的返回结果。
type ModelResponse struct {
	Message *Message
}

// ModelNext 表示 ModelMiddleware 链的下一跳。
type ModelNext func(ctx context.Context, req *ModelRequest) (*ModelResponse, error)

// ModelMiddleware 拦截每一次 LLM 请求与响应（洋葱模型）。
type ModelMiddleware func(next ModelNext) ModelNext

// ToolRequest 描述一次工具调用请求上下文。
type ToolRequest struct {
	Call     ToolCall
	Metadata map[string]any
}

// ToolResponse 描述一次工具调用返回消息。
type ToolResponse struct {
	Message Message
}

// ToolNext 表示 ToolMiddleware 链的下一跳。
type ToolNext func(ctx context.Context, req *ToolRequest) (*ToolResponse, error)

// ToolMiddleware 拦截每一次工具调用（洋葱模型）。
type ToolMiddleware func(next ToolNext) ToolNext

func chainRunMiddleware(mws []RunMiddleware, endpoint RunNext) RunNext {
	next := endpoint
	for i := len(mws) - 1; i >= 0; i-- {
		if mws[i] != nil {
			next = mws[i](next)
		}
	}
	return next
}

func chainModelMiddleware(mws []ModelMiddleware, endpoint ModelNext) ModelNext {
	next := endpoint
	for i := len(mws) - 1; i >= 0; i-- {
		if mws[i] != nil {
			next = mws[i](next)
		}
	}
	return next
}

func chainToolMiddleware(mws []ToolMiddleware, endpoint ToolNext) ToolNext {
	next := endpoint
	for i := len(mws) - 1; i >= 0; i-- {
		if mws[i] != nil {
			next = mws[i](next)
		}
	}
	return next
}
