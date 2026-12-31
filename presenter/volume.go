package presenter

import (
	"context"
	"encoding/json"
	"fmt"
)

// BodyAwareSnapshotStore 是可选的快照存储扩展：保存时同时
// 记录本轮被引用正文的字节数，存储层据此做会话级体积
// 叫停统计（MeasureSessionVolume 口径）。产生端若存储实现
// 本接口应优先走它，否则退回 SnapshotStore.Save。
type BodyAwareSnapshotStore interface {
	SnapshotStore
	SaveWithBodyBytes(ctx context.Context, snap TurnViewSnapshot, bodyBytes int) error
}

// StopLineRatio 是快照体积叫停线：单会话快照平均体积超过
// 正文的 2 倍即触发瘦身（引用制失效的信号，说明有正文
// 副本混进了快照）。
const StopLineRatio = 2.0

// VolumeReport 是一份快照的体积测量结果，供监控指标与叫停
// 判断使用（体积监控指标可查是 1B 验收项）。
type VolumeReport struct {
	SnapshotBytes int     `json:"snapshot_bytes"`
	BodyBytes     int     `json:"body_bytes"`
	Ratio         float64 `json:"ratio"` // SnapshotBytes / BodyBytes；正文为 0 时为 0
	OverStopLine  bool    `json:"over_stop_line"`
}

// MeasureVolume 测量快照序列化体积与正文体积之比。bodyBytes
// 是本轮被引用正文的总字节数（消息存储口径），由调用方给出。
func MeasureVolume(s TurnViewSnapshot, bodyBytes int) (VolumeReport, error) {
	data, err := json.Marshal(s)
	if err != nil {
		return VolumeReport{}, err
	}
	rep := VolumeReport{SnapshotBytes: len(data), BodyBytes: bodyBytes}
	if bodyBytes > 0 {
		rep.Ratio = float64(len(data)) / float64(bodyBytes)
		rep.OverStopLine = rep.Ratio > StopLineRatio
	}
	return rep, nil
}

// SessionVolume 汇总一个会话全部快照的平均体积比。
type SessionVolume struct {
	Snapshots     int     `json:"snapshots"`
	SnapshotBytes int     `json:"snapshot_bytes"`
	BodyBytes     int     `json:"body_bytes"`
	AverageRatio  float64 `json:"average_ratio"`
	OverStopLine  bool    `json:"over_stop_line"`
}

// MeasureSessionVolume 按叫停线口径汇总：平均每份快照体积
// 与平均每轮正文体积之比超过 StopLineRatio 即叫停。
func MeasureSessionVolume(snaps []TurnViewSnapshot, bodyBytesPerTurn []int) (SessionVolume, error) {
	var out SessionVolume
	out.Snapshots = len(snaps)
	for i, s := range snaps {
		data, err := json.Marshal(s)
		if err != nil {
			return SessionVolume{}, err
		}
		out.SnapshotBytes += len(data)
		if i < len(bodyBytesPerTurn) {
			out.BodyBytes += bodyBytesPerTurn[i]
		}
	}
	if out.Snapshots > 0 && out.BodyBytes > 0 {
		out.AverageRatio = float64(out.SnapshotBytes) / float64(out.BodyBytes)
		out.OverStopLine = out.AverageRatio > StopLineRatio
	}
	return out, nil
}

// Slim 对快照做确定性瘦身（不改变语义状态，只丢可再生的
// 展示细节），按顺序：
//  1. 已解决审批的摘要与参数预览；
//  2. 已处理错误卡的建议与细节预览；
//  3. 已回答反问的选项（保留问题与答案）；
//  4. 全部引用预览（保留 ID，端侧按需回源取正文）。
//
// 返回瘦身后快照。原快照不被修改。
func Slim(s TurnViewSnapshot) TurnViewSnapshot {
	out := s
	out.Approvals = append([]PendingApproval(nil), s.Approvals...)
	out.Queue = append([]QueuedItem(nil), s.Queue...)
	out.Steps = append([]StepNode(nil), s.Steps...)
	out.Errors = append([]ErrorCard(nil), s.Errors...)
	out.Asks = make([]AskCard, len(s.Asks))
	for i, a := range s.Asks {
		a.Questions = append([]AskQuestion(nil), a.Questions...)
		out.Asks[i] = a
	}

	for i := range out.Approvals {
		if out.Approvals[i].Status.IsResolved() {
			out.Approvals[i].Summary = ""
			out.Approvals[i].ArgsRef.Preview = ""
		}
	}
	for i := range out.Errors {
		if out.Errors[i].Status != ErrorActive {
			out.Errors[i].Suggestion = ""
			out.Errors[i].DetailRef.Preview = ""
		}
	}
	for i := range out.Asks {
		if out.Asks[i].Status == AskAnswered {
			for j := range out.Asks[i].Questions {
				out.Asks[i].Questions[j].Options = nil
			}
		}
	}
	out.eachRef(func(r *Ref) { r.Preview = "" })
	return out
}

// EncodeWithBudget 序列化快照并守住字节预算：超预算先 Slim，
// 瘦身后仍超则显式返回 ErrSnapshotTooLarge（叫停），绝不
// 静默截断出损坏的快照。
func EncodeWithBudget(s TurnViewSnapshot, maxBytes int) ([]byte, error) {
	data, err := EncodeSnapshot(s)
	if err != nil {
		return nil, err
	}
	if maxBytes <= 0 || len(data) <= maxBytes {
		return data, nil
	}
	data, err = EncodeSnapshot(Slim(s))
	if err != nil {
		return nil, err
	}
	if len(data) > maxBytes {
		return nil, fmt.Errorf("%w: 瘦身后 %d 字节 > 预算 %d", ErrSnapshotTooLarge, len(data), maxBytes)
	}
	return data, nil
}
