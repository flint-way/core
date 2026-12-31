# Presenter 三端接入说明（app / web / cli）

presenter 是无头语义投影层：core 把审批、排队/打断、步骤树、反问卡、
错误卡、思考折叠归约成一份三端共用的 `TurnView`，端侧只做薄渲染，
不再各写一份状态机映射。流式 token/reasoning delta 是热路径，
**不进 presenter**，仍走原有流式通道；presenter 只承载离散语义状态。

## 启用（宿主装配，一处）

```go
st, _ := sqlite.Open(path) // 或 mem.NewBundle()
ag, _ := agent.New(
    agent.WithStores(st.Bundle()),
    agent.WithPresenter(agent.PresenterConfig{}), // Store 缺省取 Bundle.Presenter
)
// 或对已有 Agent：ag.EnablePresenter(agent.PresenterConfig{Store: ...})
```

不启用时零行为变化：现有事件流、回调、审批流程完全不变（有测试守卫）。

## 实时消费：Patch 增量

```go
unsub := ag.SubscribePresenter(func(u agent.PresenterUpdate) {
    // 回调在产生端 goroutine 同步调用：必须快速非阻塞，
    // 重活（转发网络、刷 UI）请自行入队。
})
```

`PresenterUpdate`（JSON 契约，web 经宿主转发同一结构）：

| 字段 | 语义 |
|---|---|
| `reset=true` + `view` | 新一轮开始：丢弃本地旧状态，以 `view` 为权威全量 |
| `patches` | 增量补丁：`upsert` 整项替换 / `remove` 按 ID 删除 / `meta` 整组替换轮次标量 |
| `revision` | 本轮单调递增；发现跳号 → 调 `ag.PresenterView()` 全量对账，不要猜中间状态 |
| `snapshot` | 仅轮次结束携带：已冻结（并尝试落盘）的 `TurnViewSnapshot` |
| `err` | 归约/落盘失败已出声；不要静默吞，至少记录并提示 |

同一更新也同步发布到事件总线 `agent.EventPresenter`
（`Event.Data` 为 `PresenterUpdate`），已订阅总线的端可二选一，
**不要两路都消费**（会重复应用补丁；补丁本身幂等，但浪费）。

一轮 = 一次 `Run`（`turn_id = run_id`）。followup/抢占在同一 Run
内续跑不另开轮次；排队项在投影内以 queued/consumed/deferred/
cleared 状态呈现，deferred 项跨轮携带、下一轮以等待态回放。

## 历史消费：快照直读

轮次结束（含中断/错误/软着陆）自动冻结快照落盘
（sqlite `turn_view_snapshots` 表，引用制：只存状态枚举 +
引用 ID/截断预览，不存正文副本）。

```go
snaps := st.PresenterSnapshots()          // presenter.SnapshotStore
list, _ := snaps.List(ctx, sessionID)     // StartedAt 升序，历史渲染顺序
snap, found, _ := snaps.Load(ctx, turnID)
view := snap.Restore(presenter.RestoreOptions{}) // 待处理审批默认取消收口
```

- `schema_version`：当前 1。更高版本快照只读降级读入
  （`snap.Degraded=true`，端侧提示「部分状态可能不完整」），
  禁止回写覆盖。
- 引用悬空：原始内容被清理后，`Ref.Missing=true`，
  渲染 `Ref.DisplayPreview()`（「原始内容已删除」占位），
  步骤/审批等语义结构保留。宿主经
  `sqlite.WithPresenterRefResolver` 注入存在性判定；
  清理前用 `snap.ReferencedIDs()` 查引用清单，
  或 `TombstoneSnapshot` 留墓碑。
- 体积叫停：单份预算默认 256KiB（`WithPresenterMaxBytes` /
  `PresenterConfig.SnapshotMaxBytes`），超限先瘦身、仍超
  报错且不落盘（错误经 `PresenterUpdate.Err` 出声）。
  会话级平均「快照/正文」比 > 2 为叫停线，
  `snaps.SessionVolume(ctx, sessionID)` 可查（监控指标）。

## 用户动作回传

批准/拒绝/回答/重试等动作仍走既有通道
（`InteractionHandler.ConfirmTool/AskUser/ApprovePlan`、
`RemoveQueuedInput` 等），core 在源头产生 presenter 事件，
端侧不需要、也不应该自己改投影状态。`presenter.ValidateAction/
ApplyAction` 供端侧做乐观本地收口与合法性校验；core 的
`approval_resolved` 等事件随后到达时幂等无-op。

审批 ID = 工具调用 ID；反问/计划审批 ID 由 core 生成
（`ask-<n>` / `plan-<n>`）。反问答案键统一 `q<序号>`。
`Remembered` 目前仅 fast 模式 L1 一键放行时置位；
端侧「记住此选择」若经 `AllowToolForSession` 实现，
投影里不单独记录（已知限制）。

## 已知限制（v1）

- todo 清单不进投影（跨轮模型记忆，非本轮步骤树）；
  步骤树只来自 `update_steps`，节点 ID 按位置派生 `step-<i>`，
  改名视为同节点更新。
- 排队项提升（Promote）更新模式但投影内位置不变。
- 用户消息附件不进 `UserRef`（附件引用只在排队项上）。
- 独立桥（`NewPresenterBridge` + 手动 `HandleEvent`）只翻译
  总线事件：队列删除/编辑、审批/反问结局、轮次结局与错误卡
  需显式 `Apply` presenter 事件；Agent 装配路径全部自动。
- 快照落盘在 Run 出口同步执行（sqlite 单写约毫秒级）；
  落盘失败不改变 Run 结果，经 `PresenterUpdate.Err` 与
  `bridge.LastError()` 出声。
