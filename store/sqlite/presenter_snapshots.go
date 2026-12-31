package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/flint-way/core/presenter"
)

// DefaultPresenterMaxBytes 是单份 TurnViewSnapshot 的默认字节
// 预算。引用制下正常快照远小于此；超限说明有正文副本混入，
// 先 Slim 瘦身、仍超则叫停报错（ErrSnapshotTooLarge），绝不
// 静默截断出损坏快照，也绝不写半份。
const DefaultPresenterMaxBytes = 256 << 10

// presenterSnapshotStore 把 presenter.TurnViewSnapshot 落到
// turn_view_snapshots 表：JSON 引用制快照 + 冗余索引列
// （session/schema_version/revision/outcome/体积）。
type presenterSnapshotStore struct{ s *Store }

var (
	_ presenter.SnapshotStore          = (*presenterSnapshotStore)(nil)
	_ presenter.BodyAwareSnapshotStore = (*presenterSnapshotStore)(nil)
	_ presenter.Tombstoner             = (*presenterSnapshotStore)(nil)
)

// PresenterSnapshots 返回 presenter 快照存储（同时实现
// SnapshotStore / BodyAwareSnapshotStore / Tombstoner）。
func (s *Store) PresenterSnapshots() *presenterSnapshotStore {
	return &presenterSnapshotStore{s: s}
}

func (p *presenterSnapshotStore) maxBytes() int {
	if p.s.opts.presenterMaxBytes > 0 {
		return p.s.opts.presenterMaxBytes
	}
	return DefaultPresenterMaxBytes
}

// Save 保存快照（同 TurnID 覆盖）。Degraded（高版本降级读入）
// 快照禁止回写；超预算瘦身后仍超显式报错且不落盘。
func (p *presenterSnapshotStore) Save(ctx context.Context, snap presenter.TurnViewSnapshot) error {
	return p.save(ctx, snap, -1)
}

// SaveWithBodyBytes 同 Save，并记录本轮被引用正文的字节数，
// 供 SessionVolume 体积叫停统计。bodyBytes<0 表示未知。
func (p *presenterSnapshotStore) SaveWithBodyBytes(ctx context.Context, snap presenter.TurnViewSnapshot, bodyBytes int) error {
	return p.save(ctx, snap, bodyBytes)
}

func (p *presenterSnapshotStore) save(ctx context.Context, snap presenter.TurnViewSnapshot, bodyBytes int) error {
	data, err := presenter.EncodeWithBudget(snap, p.maxBytes())
	if err != nil {
		return err
	}
	// EncodeWithBudget 可能已瘦身：以实际落盘字节为准记账；
	// schema_version 0 由 Encode 补为当前版本，列值同口径。
	version := snap.SchemaVersion
	if version == 0 {
		version = presenter.CurrentSchemaVersion
	}
	tombstone := 0
	if snap.Tombstone {
		tombstone = 1
	}
	if bodyBytes < 0 {
		// 未知正文体积：保留此前记录，不把已知值洗成 0。
		_, err = p.s.db.ExecContext(ctx, `
INSERT INTO turn_view_snapshots
	(turn_id, session_id, run_id, schema_version, revision, outcome, tombstone,
	 snapshot_bytes, body_bytes, snapshot_json, started_at, finished_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?)
ON CONFLICT(turn_id) DO UPDATE SET
	session_id=excluded.session_id, run_id=excluded.run_id,
	schema_version=excluded.schema_version, revision=excluded.revision,
	outcome=excluded.outcome, tombstone=excluded.tombstone,
	snapshot_bytes=excluded.snapshot_bytes,
	snapshot_json=excluded.snapshot_json,
	started_at=excluded.started_at, finished_at=excluded.finished_at,
	updated_at=excluded.updated_at`,
			snap.TurnID, snap.SessionID, snap.RunID, version, snap.Revision,
			string(snap.Outcome), tombstone, len(data), string(data),
			formatTime(snap.StartedAt), formatTime(snap.FinishedAt),
			formatTime(time.Now()))
	} else {
		_, err = p.s.db.ExecContext(ctx, `
INSERT INTO turn_view_snapshots
	(turn_id, session_id, run_id, schema_version, revision, outcome, tombstone,
	 snapshot_bytes, body_bytes, snapshot_json, started_at, finished_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(turn_id) DO UPDATE SET
	session_id=excluded.session_id, run_id=excluded.run_id,
	schema_version=excluded.schema_version, revision=excluded.revision,
	outcome=excluded.outcome, tombstone=excluded.tombstone,
	snapshot_bytes=excluded.snapshot_bytes, body_bytes=excluded.body_bytes,
	snapshot_json=excluded.snapshot_json,
	started_at=excluded.started_at, finished_at=excluded.finished_at,
	updated_at=excluded.updated_at`,
			snap.TurnID, snap.SessionID, snap.RunID, version, snap.Revision,
			string(snap.Outcome), tombstone, len(data), bodyBytes, string(data),
			formatTime(snap.StartedAt), formatTime(snap.FinishedAt),
			formatTime(time.Now()))
	}
	if err != nil {
		return fmt.Errorf("sqlite: save turn snapshot %q: %w", snap.TurnID, err)
	}
	return nil
}

// decode 把落盘 JSON 解回快照并做悬空降级标记（只作用于
// 返回副本，不回写）。高版本快照 Degraded 只读读入；
// JSON 损坏显式报错，绝不返回半成品冒充成功。
func (p *presenterSnapshotStore) decode(data string) (presenter.TurnViewSnapshot, error) {
	snap, err := presenter.DecodeSnapshot([]byte(data))
	if err != nil {
		return presenter.TurnViewSnapshot{}, err
	}
	if p.s.opts.presenterRefResolver != nil {
		snap.MarkDanglingRefs(p.s.opts.presenterRefResolver)
	}
	return snap, nil
}

// Load 按 turnID 读取；不存在返回 found=false，不报错。
func (p *presenterSnapshotStore) Load(ctx context.Context, turnID string) (presenter.TurnViewSnapshot, bool, error) {
	var data string
	err := p.s.db.QueryRowContext(ctx,
		`SELECT snapshot_json FROM turn_view_snapshots WHERE turn_id = ?`, turnID).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return presenter.TurnViewSnapshot{}, false, nil
	}
	if err != nil {
		return presenter.TurnViewSnapshot{}, false, fmt.Errorf("sqlite: load turn snapshot %q: %w", turnID, err)
	}
	snap, err := p.decode(data)
	if err != nil {
		return presenter.TurnViewSnapshot{}, false, err
	}
	return snap, true, nil
}

// List 按会话列出快照（StartedAt 升序，TurnID 兜底，历史渲染顺序）。
func (p *presenterSnapshotStore) List(ctx context.Context, sessionID string) ([]presenter.TurnViewSnapshot, error) {
	rows, err := p.s.db.QueryContext(ctx, `
SELECT snapshot_json FROM turn_view_snapshots
WHERE session_id = ?
ORDER BY started_at ASC, turn_id ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list turn snapshots: %w", err)
	}
	defer rows.Close()
	var out []presenter.TurnViewSnapshot
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, fmt.Errorf("sqlite: scan turn snapshot: %w", err)
		}
		snap, err := p.decode(data)
		if err != nil {
			return nil, err
		}
		out = append(out, snap)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list turn snapshots: %w", err)
	}
	return out, nil
}

// Delete 删除快照（不存在也成功，幂等）。
func (p *presenterSnapshotStore) Delete(ctx context.Context, turnID string) error {
	if _, err := p.s.db.ExecContext(ctx,
		`DELETE FROM turn_view_snapshots WHERE turn_id = ?`, turnID); err != nil {
		return fmt.Errorf("sqlite: delete turn snapshot %q: %w", turnID, err)
	}
	return nil
}

// TombstoneSnapshot 给已存快照留墓碑：抹除引用预览与摘要，
// 只保留结构与状态。不存在显式报错（清理流程据此知道删错
// 对象）；高版本降级快照禁止回写，同样显式报错。
func (p *presenterSnapshotStore) TombstoneSnapshot(ctx context.Context, turnID string, at time.Time) error {
	// 直接读原始 JSON（不做悬空标记），避免把降级标记写回。
	var data string
	err := p.s.db.QueryRowContext(ctx,
		`SELECT snapshot_json FROM turn_view_snapshots WHERE turn_id = ?`, turnID).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: 快照 %q 不存在", presenter.ErrInvalidSnapshot, turnID)
	}
	if err != nil {
		return fmt.Errorf("sqlite: load turn snapshot %q: %w", turnID, err)
	}
	snap, err := presenter.DecodeSnapshot([]byte(data))
	if err != nil {
		return err
	}
	snap.MarkTombstone(at)
	return p.save(ctx, snap, -1)
}

// SessionVolume 汇总一个会话的快照体积（叫停线口径：平均
// 快照体积与平均正文体积之比 > presenter.StopLineRatio 即
// OverStopLine，说明引用制失效、有正文副本混入）。正文体积
// 未记录（body_bytes=0）的快照不计入正文分母。
func (p *presenterSnapshotStore) SessionVolume(ctx context.Context, sessionID string) (presenter.SessionVolume, error) {
	var out presenter.SessionVolume
	err := p.s.db.QueryRowContext(ctx, `
SELECT COUNT(*), COALESCE(SUM(snapshot_bytes),0), COALESCE(SUM(body_bytes),0)
FROM turn_view_snapshots WHERE session_id = ?`, sessionID).
		Scan(&out.Snapshots, &out.SnapshotBytes, &out.BodyBytes)
	if err != nil {
		return presenter.SessionVolume{}, fmt.Errorf("sqlite: session volume: %w", err)
	}
	if out.Snapshots > 0 && out.BodyBytes > 0 {
		out.AverageRatio = float64(out.SnapshotBytes) / float64(out.BodyBytes)
		out.OverStopLine = out.AverageRatio > presenter.StopLineRatio
	}
	return out, nil
}
