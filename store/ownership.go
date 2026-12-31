package store

// 存储归属（P3 整改口径，存量不迁、新功能按此走）：
//
//   - 业务表留 app：剪贴板/文档索引/个人画像/记忆/待办等
//     产品业务数据归 app 的 assistant.db（app/internal/store），
//     core 不建、不读、不感知其 schema。
//   - 运行态归 core：会话/消息/Run/里程碑/检查点/经验/
//     邮箱/审计/轨迹/presenter 快照由 core Bundle 窄接口
//     承载，端侧只经 Bundle 注入，不直连表。
//   - 可选运行态懒建：eval_*/task_board 仅评测与多智能体
//     任务板用到，默认不建表，首次写入才建；存量空表打开
//     时清理，非空表原样保留（不迁移、不删数据）。
//   - 新功能走 Bundle：新增持久化先在 Bundle 加窄接口 +
//     mem/sqlite 双实现，禁止端侧新开散表或直连 core 表；
//     纯业务数据则进 app assistant.db，不进 core。
//
// 下列清单是归属的机器可查版本，sqlite schema 测试据此
// 校验默认建表集合，防止业务表/可选表悄悄回流默认 schema。

// RuntimeTables 是 core 默认建的运行态表（不含 FTS 影子表）。
var RuntimeTables = []string{
	"sessions", "messages", "runs", "milestones", "checkpoints",
	"experiences", "agent_messages", "audit_logs", "traces",
	"turn_view_snapshots",
}

// LazyTables 是 core 可选运行态表：首次写入才建，空表清理。
var LazyTables = []string{"task_board", "eval_runs", "eval_results"}

// AppBusinessTables 是 app assistant.db 的业务表，core 禁建。
var AppBusinessTables = []string{
	"clipboard_items", "doc_sources", "doc_files",
	"memory_candidates", "batch_ops",
	"personal_profile", "personal_memories", "personal_todos",
}
