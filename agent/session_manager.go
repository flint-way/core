package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/flint-way/core/store"
)

// SessionFactory 为指定 sessionID 构造独立的 *Agent 实例。
// 建议共享底层的 provider.Registry、ModelRouter 等线程安全组件，但不要共享同一个可变 *Agent。
type SessionFactory func(ctx context.Context, sessionID string) (*Agent, error)

// SessionManagerConfig 配置原生多会话并发管理器。
type SessionManagerConfig struct {
	Stores  store.Bundle
	Factory SessionFactory
}

// SessionManager 提供基于 sessionID 隔离的多会话并发运行、状态隔离与 SQLite/Store 持久化恢复能力。
type SessionManager struct {
	stores  store.Bundle
	factory SessionFactory

	mu       sync.RWMutex
	sessions map[string]*Agent
}

// NewSessionManager 创建多会话并发管理器。
func NewSessionManager(cfg SessionManagerConfig) (*SessionManager, error) {
	if cfg.Factory == nil {
		return nil, errors.New("agent: SessionFactory is nil")
	}
	return &SessionManager{
		stores:   cfg.Stores,
		factory:  cfg.Factory,
		sessions: make(map[string]*Agent),
	}, nil
}

// Create 创建新会话记录（若 id 为空则自动生成）并初始化独立 *Agent。
func (m *SessionManager) Create(ctx context.Context, id, title string) (*store.SessionRecord, *Agent, error) {
	sid := strings.TrimSpace(id)
	if sid == "" {
		sid = fmt.Sprintf("sess-%d", time.Now().UnixNano())
	}
	ag, err := m.factory(ctx, sid)
	if err != nil {
		return nil, nil, err
	}
	now := time.Now().UTC()
	rec := &store.SessionRecord{
		ID:        sid,
		Title:     title,
		WorkDir:   ag.WorkDir,
		Model:     ag.Model,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if m.stores.Sessions != nil {
		if err := m.stores.Sessions.Create(ctx, rec); err != nil {
			_ = ag.Close()
			return nil, nil, err
		}
	}

	m.mu.Lock()
	if old, ok := m.sessions[sid]; ok && old != nil {
		_ = old.Close()
	}
	m.sessions[sid] = ag
	m.mu.Unlock()

	return rec, ag, nil
}

// GetOrLoad 获取活跃会话对应的 *Agent；若未在内存中则通过 Factory 创建并从 Stores.Sessions 恢复历史消息。
func (m *SessionManager) GetOrLoad(ctx context.Context, sessionID string) (*Agent, error) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return nil, errors.New("agent: sessionID is empty")
	}

	m.mu.RLock()
	if ag, ok := m.sessions[sid]; ok && ag != nil {
		m.mu.RUnlock()
		return ag, nil
	}
	m.mu.RUnlock()

	ag, err := m.factory(ctx, sid)
	if err != nil {
		return nil, err
	}

	// 若持久化层存在历史消息，恢复到新 Agent 实例
	if m.stores.Sessions != nil {
		if _, gErr := m.stores.Sessions.Get(ctx, sid); errors.Is(gErr, store.ErrNotFound) {
			_ = m.stores.Sessions.Create(ctx, &store.SessionRecord{
				ID:      sid,
				WorkDir: ag.WorkDir,
				Model:   ag.Model,
			})
		} else if gErr == nil {
			if persisted, mErr := m.stores.Sessions.GetMessages(ctx, sid); mErr == nil && len(persisted) > 0 {
				restored := make([]Message, 0, len(persisted))
				for _, pm := range persisted {
					restored = append(restored, Message{
						Role:        pm.Role,
						Message:     pm.Message,
						Reasoning:   pm.Reasoning,
						Attachments: pm.Attachments,
						ToolCalls:   pm.ToolCalls,
						ToolCallID:  pm.ToolCallID,
					})
				}
				ag.runMu.Lock()
				ag.Messages = restored
				ag.runMu.Unlock()
			}
		}
	}

	m.mu.Lock()
	// 双重检查避免并发重复创建
	if existing, ok := m.sessions[sid]; ok && existing != nil {
		m.mu.Unlock()
		_ = ag.Close()
		return existing, nil
	}
	m.sessions[sid] = ag
	m.mu.Unlock()
	return ag, nil
}

// Run 在指定会话中执行同步推理（不同 sessionID 完全并发、互不阻塞）。
func (m *SessionManager) Run(ctx context.Context, sessionID, input string) (string, error) {
	return m.RunStream(ctx, sessionID, input, nil)
}

// RunStream 在指定会话中执行流式推理，并在结束后将最新消息持久化至 Stores.Sessions。
func (m *SessionManager) RunStream(ctx context.Context, sessionID, input string, onChunk func(string)) (string, error) {
	ag, err := m.GetOrLoad(ctx, sessionID)
	if err != nil {
		return "", err
	}
	var out string
	if onChunk != nil {
		out, err = ag.RunStream(ctx, input, onChunk)
	} else {
		out, err = ag.Run(ctx, input)
	}
	if m.stores.Sessions != nil {
		ag.runMu.Lock()
		msgs := append([]Message(nil), ag.Messages...)
		ag.runMu.Unlock()

		recs := make([]*store.MessageRecord, 0, len(msgs))
		for i, msg := range msgs {
			recs = append(recs, &store.MessageRecord{
				ID:          fmt.Sprintf("%s-m-%d", sessionID, i+1),
				SessionID:   sessionID,
				Seq:         i + 1,
				Role:        msg.Role,
				Message:     msg.Message,
				Reasoning:   msg.Reasoning,
				Attachments: msg.Attachments,
				ToolCalls:   msg.ToolCalls,
				ToolCallID:  msg.ToolCallID,
			})
		}
		_ = m.stores.Sessions.ReplaceMessages(ctx, sessionID, recs)
	}
	return out, err
}

// Delete 关闭活跃会话实例并从持久化存储删除。
func (m *SessionManager) Delete(ctx context.Context, sessionID string) error {
	m.mu.Lock()
	ag, ok := m.sessions[sessionID]
	if ok {
		delete(m.sessions, sessionID)
	}
	m.mu.Unlock()

	if ok && ag != nil {
		_ = ag.Close()
	}
	if m.stores.Sessions != nil {
		return m.stores.Sessions.Delete(ctx, sessionID)
	}
	return nil
}

// List 列出持久化会话列表。
func (m *SessionManager) List(ctx context.Context, limit int) ([]*store.SessionRecord, error) {
	if m.stores.Sessions == nil {
		return nil, nil
	}
	return m.stores.Sessions.List(ctx, limit)
}

// ActiveCount 返回当前内存中的活跃会话数。
func (m *SessionManager) ActiveCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.sessions)
}

// Close 优雅关闭所有活跃会话的 Agent 及底层存储连接。
func (m *SessionManager) Close() error {
	m.mu.Lock()
	agents := make([]*Agent, 0, len(m.sessions))
	for _, ag := range m.sessions {
		if ag != nil {
			agents = append(agents, ag)
		}
	}
	m.sessions = make(map[string]*Agent)
	m.mu.Unlock()

	var errs []error
	for _, ag := range agents {
		if err := ag.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if err := m.stores.Close(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
