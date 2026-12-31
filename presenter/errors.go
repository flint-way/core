package presenter

import "errors"

// 哨兵错误：所有拒绝都显式返回，绝不静默吞掉（静默失败是
// 本项目明确反感的故障模式）。调用方用 errors.Is 判断。
var (
	// ErrHotPathDelta 表示传入了流式 delta 类事件。冷热分离：
	// delta 直通端侧渲染层，不进 presenter 归约。
	ErrHotPathDelta = errors.New("presenter: 流式 delta 不进 presenter（冷热分离）")
	// ErrUnknownEvent 表示事件 Kind 不在已知集合内。
	ErrUnknownEvent = errors.New("presenter: 未知事件类型")
	// ErrInvalidEvent 表示事件缺少必填字段（如 ID 为空）。
	ErrInvalidEvent = errors.New("presenter: 事件字段不完整")
	// ErrCapacity 表示待处理项超过上限。待处理项永不静默丢弃，
	// 超限显式报错，由产生端背压或提示用户。
	ErrCapacity = errors.New("presenter: 待处理项超过上限")
	// ErrNotPending 表示动作目标不存在或已不在待处理状态
	// （如批准一个已超时/已取消的审批）。
	ErrNotPending = errors.New("presenter: 目标不在待处理状态")
	// ErrUnknownAction 表示动作 Kind 不在已知集合内。
	ErrUnknownAction = errors.New("presenter: 未知动作类型")
	// ErrInvalidSnapshot 表示快照数据损坏或版本非法。
	ErrInvalidSnapshot = errors.New("presenter: 快照数据无效")
	// ErrSnapshotTooLarge 表示瘦身后仍超过体积预算。
	ErrSnapshotTooLarge = errors.New("presenter: 快照超过体积预算")
)
