package agent

import "github.com/flint-way/core/presenter"

// --- Agent 装配 ---

// EnablePresenter 启用 presenter 产生端桥（幂等：重复调用
// 返回既有桥，不重复订阅）。启用后：离散 agent 事件归约成
// TurnView/Patch 经 SubscribePresenter 与事件总线
// EventPresenter 广播，轮次结束快照落盘（Store 缺省取
// store.Bundle.Presenter）。不启用时零行为变化：现有事件流
// 与回调完全不变。
func (a *Agent) EnablePresenter(cfg PresenterConfig) *PresenterBridge {
	if a == nil {
		return nil
	}
	a.presenterMu.Lock()
	defer a.presenterMu.Unlock()
	if a.presenter != nil {
		return a.presenter
	}
	if cfg.Store == nil {
		cfg.Store = a.stores.Presenter
	}
	b := NewPresenterBridge(cfg)
	b.publish = func(upd PresenterUpdate) {
		a.emitEvent(EventPresenter, upd)
	}
	a.presenter = b
	if a.Events != nil {
		b.unsub = a.Events.Subscribe(b.HandleEvent)
	}
	return b
}

// Presenter 返回已启用的桥，未启用返回 nil。
func (a *Agent) Presenter() *PresenterBridge {
	if a == nil {
		return nil
	}
	a.presenterMu.Lock()
	defer a.presenterMu.Unlock()
	return a.presenter
}

// SubscribePresenter 订阅 presenter 增量更新（自动以默认
// 配置启用桥）。回调必须快速非阻塞。
func (a *Agent) SubscribePresenter(fn func(PresenterUpdate)) func() {
	b := a.EnablePresenter(PresenterConfig{})
	if b == nil {
		return func() {}
	}
	return b.Subscribe(fn)
}

// PresenterView 返回当前轮次投影全量（未启用或尚无轮次时
// ok=false）。端侧 Revision 跳号时用它对账。
func (a *Agent) PresenterView() (presenter.TurnView, bool) {
	b := a.Presenter()
	if b == nil {
		return presenter.TurnView{}, false
	}
	return b.View()
}

func (a *Agent) presenterBridge() *PresenterBridge { return a.Presenter() }
