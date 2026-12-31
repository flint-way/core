// Package presenter 是 flint-way 的无头语义投影层（阶段 1A/1B）。
//
// 它把 core 的离散状态机——审批队列、排队/主人打断、步骤树、
// 反问卡、错误卡、思考折叠——归约成一份三端（app/web/cli）共用
// 的纯语义视图 TurnView，并以增量 Patch 输出变化。端侧只做薄
// 渲染：实时吃 Patch，历史直读 TurnViewSnapshot，不再各写一份
// 状态机映射（那正是三端漂移的来源）。
//
// 冷热分离（硬约束）：流式 token delta 是热路径，永不进
// presenter。Event 只有离散语义事件，没有 delta 类型；传入
// delta 类事件会被显式拒绝（ErrHotPathDelta），而不是静默吞掉。
// 正文、工具参数、原始错误等大块内容一律引用制（Ref 只带 ID +
// 截断预览），快照不存正文副本。
//
// 架构地图（小文件、按域拆分）：
//
//	doc.go / errors.go   包说明与哨兵错误
//	ref.go               内容引用与悬空占位
//	view.go              TurnView 活投影与克隆
//	approval.go          审批队列投影（1A 主战场）
//	queue.go             排队输入与打断态投影
//	steps.go             步骤树投影
//	cards.go             错误卡 / 反问卡 / 思考折叠投影
//	event.go             输入事件（离散语义，冷路径）
//	patch.go             增量输出
//	reduce*.go           纯增量归约（无 I/O、无时钟、确定性）
//	action.go            用户动作回传（批准/拒绝/回答/重试…）
//	snapshot*.go         TurnViewSnapshot：版本/引用/悬空/墓碑
//	volume.go            快照体积叫停线与瘦身
//	store.go             快照落盘接口与内存参考实现
//
// 产生端对接在 agent 包（presenter_bridge/translate/hooks：
// 总线翻译 + 审批/反问/错误/轮次结局显式钩子，opt-in 启用），
// sqlite 快照表在 store/sqlite（turn_view_snapshots）；
// 三端消费方式见 docs/presenter-integration.md。
//
// 本包零外部依赖、零 UI 布局字段（无 dock/弹窗/横幅概念）、
// 零端点耦合，可在 wasm 中直接使用。
package presenter
