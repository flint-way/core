package agent

import "context"

// InteractionHandler 统一封装 Core 在运行期向端侧发起的阻塞式交互请求，
// 替代散落在 Agent 上的多个裸回调字段，消除并发覆写竞态。
type InteractionHandler interface {
	ConfirmTool(ctx context.Context, call ToolCall) (approved bool, reason string)
	ApprovePlan(ctx context.Context, plan string) (approved bool, feedback string)
	AskUser(ctx context.Context, req AskUserRequest) (AskUserResponse, error)
	ExtendStepBudget(currentStep, maxStep int) int
}

// InteractionCapabilities 可选接口，用于细粒度声明某个 InteractionHandler 实际挂载了哪些交互通道。
type InteractionCapabilities interface {
	SupportsConfirmTool() bool
	SupportsApprovePlan() bool
	SupportsAskUser() bool
	SupportsStepBudget() bool
}

// InteractionFuncs 是基于函数字段的 InteractionHandler 便捷实现。
type InteractionFuncs struct {
	OnConfirmTool func(ctx context.Context, call ToolCall) (approved bool, reason string)
	OnApprovePlan func(ctx context.Context, plan string) (approved bool, feedback string)
	OnAskUser     func(ctx context.Context, req AskUserRequest) (AskUserResponse, error)
	OnStepBudget  func(currentStep, maxStep int) int
}

func (f InteractionFuncs) ConfirmTool(ctx context.Context, call ToolCall) (bool, string) {
	if f.OnConfirmTool == nil {
		return false, "未配置工具审批通道"
	}
	return f.OnConfirmTool(ctx, call)
}

func (f InteractionFuncs) ApprovePlan(ctx context.Context, plan string) (bool, string) {
	if f.OnApprovePlan == nil {
		return true, ""
	}
	return f.OnApprovePlan(ctx, plan)
}

func (f InteractionFuncs) AskUser(ctx context.Context, req AskUserRequest) (AskUserResponse, error) {
	if f.OnAskUser == nil {
		return AskUserResponse{}, nil
	}
	return f.OnAskUser(ctx, req)
}

func (f InteractionFuncs) ExtendStepBudget(currentStep, maxStep int) int {
	if f.OnStepBudget == nil {
		return 0
	}
	return f.OnStepBudget(currentStep, maxStep)
}

func (f InteractionFuncs) SupportsConfirmTool() bool { return f.OnConfirmTool != nil }
func (f InteractionFuncs) SupportsApprovePlan() bool { return f.OnApprovePlan != nil }
func (f InteractionFuncs) SupportsAskUser() bool     { return f.OnAskUser != nil }
func (f InteractionFuncs) SupportsStepBudget() bool  { return f.OnStepBudget != nil }

// SetInteractionHandler 并发安全地设置交互处理器。
func (a *Agent) SetInteractionHandler(h InteractionHandler) {
	if a == nil {
		return
	}
	a.interactionMu.Lock()
	a.interaction = h
	a.interactionMu.Unlock()
}

// GetInteractionHandler 并发安全地读取当前交互处理器。
func (a *Agent) GetInteractionHandler() InteractionHandler {
	if a == nil {
		return nil
	}
	a.interactionMu.RLock()
	defer a.interactionMu.RUnlock()
	return a.interaction
}

func (a *Agent) canConfirmTool() (InteractionHandler, bool) {
	h := a.GetInteractionHandler()
	if h == nil {
		return nil, false
	}
	if caps, ok := h.(InteractionCapabilities); ok && !caps.SupportsConfirmTool() {
		return nil, false
	}
	return h, true
}

func (a *Agent) canApprovePlan() (InteractionHandler, bool) {
	h := a.GetInteractionHandler()
	if h == nil {
		return nil, false
	}
	if caps, ok := h.(InteractionCapabilities); ok && !caps.SupportsApprovePlan() {
		return nil, false
	}
	return h, true
}

func (a *Agent) canAskUser() (InteractionHandler, bool) {
	h := a.GetInteractionHandler()
	if h == nil {
		return nil, false
	}
	if caps, ok := h.(InteractionCapabilities); ok && !caps.SupportsAskUser() {
		return nil, false
	}
	return h, true
}

func (a *Agent) canExtendStepBudget() (InteractionHandler, bool) {
	h := a.GetInteractionHandler()
	if h == nil {
		return nil, false
	}
	if caps, ok := h.(InteractionCapabilities); ok && !caps.SupportsStepBudget() {
		return nil, false
	}
	return h, true
}
