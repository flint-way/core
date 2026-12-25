package eval

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/flint-way/core/store"
)

// EvolutionConfig 配置受控自进化生命周期的降权淘汰阈值。
type EvolutionConfig struct {
	MaxFailCount        int64   // 失败次数达到此阈值自动淘汰（默认 3）
	MaxFailRatio        float64 // 失败率超过此阈值且达到最小样本数时淘汰（默认 0.5）
	MinFeedbackForDecay int64   // 触发比例淘汰的最小总反馈样本数（默认 4）
}

// DefaultEvolutionConfig 返回默认进化配置。
func DefaultEvolutionConfig() EvolutionConfig {
	return EvolutionConfig{
		MaxFailCount:        3,
		MaxFailRatio:        0.5,
		MinFeedbackForDecay: 4,
	}
}

// EvolutionManager 管理 draft -> verified -> deprecated 受控自进化闭环。
type EvolutionManager struct {
	expStore store.ExperienceStore
	harness  *Harness
	cfg      EvolutionConfig
}

// NewEvolutionManager 创建经验进化管理器。
func NewEvolutionManager(expStore store.ExperienceStore, harness *Harness, cfg EvolutionConfig) *EvolutionManager {
	def := DefaultEvolutionConfig()
	if cfg.MaxFailCount <= 0 {
		cfg.MaxFailCount = def.MaxFailCount
	}
	if cfg.MaxFailRatio <= 0 {
		cfg.MaxFailRatio = def.MaxFailRatio
	}
	if cfg.MinFeedbackForDecay <= 0 {
		cfg.MinFeedbackForDecay = def.MinFeedbackForDecay
	}
	return &EvolutionManager{
		expStore: expStore,
		harness:  harness,
		cfg:      cfg,
	}
}

// DistillDraft 从失败轨迹或人工纠错中蒸馏生成 draft 候选经验（默认隔离，不进入生产召回）。
func (m *EvolutionManager) DistillDraft(ctx context.Context, scope, category, title, content string, tags []string, sourceTraceID string) (*store.ExperienceRecord, error) {
	if m == nil || m.expStore == nil {
		return nil, errors.New("eval: ExperienceStore is nil")
	}
	rec := &store.ExperienceRecord{
		ID:            fmt.Sprintf("exp-%d", time.Now().UnixNano()),
		Scope:         scope,
		Category:      category,
		Status:        store.ExperienceStatusDraft,
		Title:         title,
		Content:       content,
		Tags:          tags,
		SourceTraceID: sourceTraceID,
	}
	if err := m.expStore.Save(ctx, rec); err != nil {
		return nil, err
	}
	return rec, nil
}

// VerifyAndPromote 通过回放/评测套件验证 draft 经验；门禁通过则晋升 verified，否则淘汰为 deprecated。
func (m *EvolutionManager) VerifyAndPromote(ctx context.Context, expID, suiteID string, cases []EvalCase, gate GatePolicy) (bool, *EvalReport, error) {
	if m == nil || m.expStore == nil || m.harness == nil {
		return false, nil, errors.New("eval: ExperienceStore or Harness is nil")
	}
	if _, err := m.expStore.Get(ctx, expID); err != nil {
		return false, nil, err
	}
	report, err := m.harness.RunSuite(ctx, suiteID, cases, gate)
	if err != nil {
		return false, report, err
	}
	if report.GatePassed {
		if err := m.expStore.UpdateStatus(ctx, expID, store.ExperienceStatusVerified); err != nil {
			return false, report, err
		}
		return true, report, nil
	}
	if err := m.expStore.UpdateStatus(ctx, expID, store.ExperienceStatusDeprecated); err != nil {
		return false, report, err
	}
	return false, report, nil
}

// ApproveManual 人工显式确认将 draft 经验晋升为 verified。
func (m *EvolutionManager) ApproveManual(ctx context.Context, expID string) error {
	if m == nil || m.expStore == nil {
		return errors.New("eval: ExperienceStore is nil")
	}
	return m.expStore.UpdateStatus(ctx, expID, store.ExperienceStatusVerified)
}

// RecordOutcomeAndDecay 记录经验在线命中反馈；若负反馈超限或过期则自动降权淘汰为 deprecated。
func (m *EvolutionManager) RecordOutcomeAndDecay(ctx context.Context, expID string, success bool) (bool, error) {
	if m == nil || m.expStore == nil {
		return false, errors.New("eval: ExperienceStore is nil")
	}
	if err := m.expStore.RecordFeedback(ctx, expID, success); err != nil {
		return false, err
	}
	rec, err := m.expStore.Get(ctx, expID)
	if err != nil {
		return false, err
	}
	if rec.Status == store.ExperienceStatusDeprecated {
		return true, nil
	}

	now := time.Now().UTC()
	shouldDeprecate := false
	if rec.ExpiresAt != nil && now.After(*rec.ExpiresAt) {
		shouldDeprecate = true
	}
	if rec.FailCount >= m.cfg.MaxFailCount {
		shouldDeprecate = true
	}
	total := rec.HitCount + rec.FailCount
	if total >= m.cfg.MinFeedbackForDecay && float64(rec.FailCount)/float64(total) > m.cfg.MaxFailRatio {
		shouldDeprecate = true
	}

	if shouldDeprecate {
		if err := m.expStore.UpdateStatus(ctx, expID, store.ExperienceStatusDeprecated); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// RecallVerified 严格仅召回未过期的 verified 经验，隔离 draft 与 deprecated。
func (m *EvolutionManager) RecallVerified(ctx context.Context, query, scope string, limit int) ([]*store.ExperienceRecord, error) {
	if m == nil || m.expStore == nil {
		return nil, errors.New("eval: ExperienceStore is nil")
	}
	recs, err := m.expStore.Search(ctx, query, scope, store.ExperienceStatusVerified, limit)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	out := make([]*store.ExperienceRecord, 0, len(recs))
	for _, r := range recs {
		if r.ExpiresAt != nil && now.After(*r.ExpiresAt) {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}
