package presenter

// PresenterUpdate 是一次归约的增量输出，三端共用同一 JSON
// 契约：Reset=true 时 View 为新一轮权威全量（丢弃本地旧
// 状态），否则按 Patches 增量对账；Revision 跳号时端侧应
// 请求全量对账，不要猜中间状态。Snapshot 仅在轮次结束时
// 携带（已尝试落盘）；Err 非空表示归约或落盘失败已出声，
// Patches 可能为空。定义在 presenter 包（P4：TS 类型由此
// 生成），agent.PresenterUpdate 为其别名。
type PresenterUpdate struct {
	SessionID string            `json:"session_id,omitempty"`
	TurnID    string            `json:"turn_id,omitempty"`
	RunID     string            `json:"run_id,omitempty"`
	Revision  int64             `json:"revision"`
	Reset     bool              `json:"reset,omitempty"`
	View      *TurnView         `json:"view,omitempty"`
	Patches   []Patch           `json:"patches,omitempty"`
	Snapshot  *TurnViewSnapshot `json:"snapshot,omitempty"`
	Err       string            `json:"err,omitempty"`
}
