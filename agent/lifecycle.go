package agent

import (
	"context"
	"fmt"
	"github.com/charmbracelet/log"
	"os"
	"strings"
)

// EnableMemorySupport 启用记忆功能
func (a *Agent) EnableMemorySupport(dir string) error {
	if a.EnableMemory {
		return nil // 已启用
	}
	store, err := NewMemoryStore(dir)
	if err != nil {
		return fmt.Errorf("初始化记忆存储失败: %w", err)
	}
	a.MemoryStore = store
	a.EnableMemory = true
	// 创建默认会话
	sess := store.Create("默认会话")
	a.setCurrentSession(sess)
	a.tokensUsed = 0
	a.ClearSteps()
	if len(sess.Messages) > 0 {
		a.Messages = append(a.Messages, sess.Messages...)
	}
	return nil
}

// NewSession 创建新会话（与 Run 互斥）
func (a *Agent) NewSession(title string) error {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	if !a.EnableMemory || a.MemoryStore == nil {
		return fmt.Errorf("记忆功能未启用，请先调用 EnableMemorySupport")
	}
	a.setCurrentSession(a.MemoryStore.Create(title))
	a.tokensUsed = 0
	if a.Cost != nil {
		a.Cost.ResetSession()
	}
	a.ClearSteps()
	if a.Checkpoints != nil {
		a.Checkpoints.Clear()
	}
	if a.ToolCache != nil {
		a.ToolCache.InvalidateAll("new_session")
	}
	if a.ToolDiscovery != nil {
		a.ToolDiscovery.ResetActivated()
	}
	a.Messages = []Message{
		{
			Role:    "system",
			Message: a.SystemPrompt,
		},
	}
	return nil
}

// ListSessions 列出所有会话
func (a *Agent) ListSessions() []*Session {
	if !a.EnableMemory || a.MemoryStore == nil {
		return nil
	}
	return a.MemoryStore.List()
}

// SwitchSession 切换会话（与 Run 互斥：不能在模型跑一半时换掉 Messages）
func (a *Agent) SwitchSession(id string) error {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	if !a.EnableMemory || a.MemoryStore == nil {
		return fmt.Errorf("记忆功能未启用")
	}
	s, ok := a.MemoryStore.Get(id)
	if !ok {
		return fmt.Errorf("会话不存在: %s", id)
	}
	a.setCurrentSession(s)
	a.tokensUsed = 0
	if a.Cost != nil {
		a.Cost.ResetSession()
	}
	a.ClearSteps()
	if a.Checkpoints != nil {
		a.Checkpoints.Clear()
	}
	if a.ToolCache != nil {
		a.ToolCache.InvalidateAll("switch_session")
	}
	if a.ToolDiscovery != nil {
		a.ToolDiscovery.ResetActivated()
	}
	a.Messages = []Message{}
	if len(s.Messages) > 0 {
		a.Messages = append(a.Messages, s.Messages...)
	} else {
		a.Messages = append(a.Messages, Message{
			Role:    "system",
			Message: a.SystemPrompt,
		})
	}
	return nil
}

// GetSessionMessages 返回指定会话的持久化消息副本（供前端回显历史对话）。
func (a *Agent) GetSessionMessages(id string) ([]Message, error) {
	if !a.EnableMemory || a.MemoryStore == nil {
		return nil, fmt.Errorf("记忆功能未启用")
	}
	s, ok := a.MemoryStore.Get(id)
	if !ok {
		return nil, fmt.Errorf("会话不存在: %s", id)
	}
	out := make([]Message, len(s.Messages))
	copy(out, s.Messages)
	return out, nil
}

// DeleteSession 删除会话（若删除当前会话则同步清空 CurrentSession 引用）。
func (a *Agent) DeleteSession(id string) error {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	if !a.EnableMemory || a.MemoryStore == nil {
		return fmt.Errorf("记忆功能未启用")
	}
	if err := a.MemoryStore.Delete(id); err != nil {
		return err
	}
	if cur := a.currentSession(); cur != nil && cur.ID == id {
		a.setCurrentSession(nil)
	}
	return nil
}

// currentSession 返回当前会话指针（sessionMu 同步，可与 SwitchSession 并发调用）。
func (a *Agent) currentSession() *Session {
	a.sessionMu.RLock()
	defer a.sessionMu.RUnlock()
	return a.CurrentSession
}

// setCurrentSession 替换当前会话指针（sessionMu 同步）。
func (a *Agent) setCurrentSession(s *Session) {
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	a.CurrentSession = s
}

// CurrentSessionID 返回当前会话 ID（供 UI 使用，可与 Run/SwitchSession 并发调用）
func (a *Agent) CurrentSessionID() string {
	if cur := a.currentSession(); cur != nil {
		return cur.ID
	}
	return ""
}

// saveMessages 保存当前消息到会话（剥离大体积 Base64 图片数据避免 JSON 膨胀）。
func (a *Agent) saveMessages() error {
	cur := a.currentSession()
	if !a.EnableMemory || a.MemoryStore == nil || cur == nil {
		return nil
	}
	sanitized := make([]Message, len(a.Messages))
	for i, m := range a.Messages {
		sanitized[i] = m
		if len(m.Attachments) > 0 {
			atts := make([]Attachment, len(m.Attachments))
			for j, att := range m.Attachments {
				atts[j] = att
				if len(att.Base64) > 1024 {
					atts[j].Base64 = "" // 仅保留文件名与 MIME 元信息，避免会话文件暴涨
				}
			}
			sanitized[i].Attachments = atts
		}
	}
	return a.MemoryStore.ReplaceMessages(cur.ID, sanitized)
}

// EnableRAGSupport 启用 RAG 知识库：加载目录下 .txt/.md 并建索引，同时注册 search_knowledge 工具按需检索。
// dir 为空时默认 ./knowledge。embedding 不可用时自动退化为 TF-IDF。
func (a *Agent) EnableRAGSupport(ctx context.Context, dir string) error {
	if dir == "" {
		if v := os.Getenv("KNOWLEDGE_DIR"); v != "" {
			dir = v
		} else {
			dir = "knowledge"
		}
	}
	embedder := NewOpenAIEmbeddingService(a.BaseUrl, a.ApiKey)
	store := NewRAGStore(embedder)
	if os.Getenv("RAG_FORCE_TFIDF") == "1" {
		store.UseTFIDF = true
	}
	n, err := store.LoadDirectory(ctx, dir)
	if err != nil {
		return fmt.Errorf("加载知识库失败: %w", err)
	}
	a.ragMu.Lock()
	a.RAGStore = store
	a.EnableRAG = n > 0
	a.RAGDir = dir
	a.ragMu.Unlock()

	// 注册 search_knowledge 工具（如果尚未注册）
	if a.registry != nil {
		if _, err := a.registry.GetTool("search_knowledge"); err != nil {
			_ = a.Register(&SearchKnowledgeTool{agent: a})
		}
	}

	log.Info("RAG 知识库已启用", "dir", dir, "chunks", n)
	return nil
}

// RAGStatus 返回知识库当前状态（供 UI 查询）。
func (a *Agent) RAGStatus() map[string]interface{} {
	a.ragMu.RLock()
	enable := a.EnableRAG
	dir := a.RAGDir
	store := a.RAGStore
	a.ragMu.RUnlock()

	status := map[string]interface{}{
		"enable": enable,
		"dir":    dir,
		"chunks": 0,
	}
	if store != nil {
		status["chunks"] = store.ChunkCount()
	}
	return status
}

func (a *Agent) RollbackToUserTurn(turnIndex int) (string, error) {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	if turnIndex < 0 {
		return "", fmt.Errorf("无效回退索引: %d", turnIndex)
	}
	seen := 0
	targetIdx := -1
	for i, m := range a.Messages {
		if m.Role == "user" {
			if seen == turnIndex {
				targetIdx = i
				break
			}
			seen++
		}
	}
	if targetIdx == -1 {
		return "", fmt.Errorf("未找到第 %d 轮用户消息", turnIndex)
	}
	rolledText := a.Messages[targetIdx].Message
	a.Messages = append([]Message{}, a.Messages[:targetIdx]...)
	_ = a.saveMessages()
	return rolledText, nil
}

// EstimateContextTokens 返回当前上下文的近似 Token 数。

func (a *Agent) InjectTodoReminder() {
	items := a.GetTodo()
	if len(items) == 0 {
		a.Messages = removeSystemMessagesWithMarker(a.Messages, todoMarker)
		return
	}
	var b strings.Builder
	b.WriteString(todoMarker)
	b.WriteString("\n")
	for i, it := range items {
		switch it.Status {
		case "in_progress":
			b.WriteString(fmt.Sprintf("%d. [进行中] %s\n", i+1, it.Content))
		case "completed":
			b.WriteString(fmt.Sprintf("%d. [已完成] %s\n", i+1, it.Content))
		default:
			b.WriteString(fmt.Sprintf("%d. [待办] %s\n", i+1, it.Content))
		}
	}
	msg := Message{Role: "system", Message: b.String()}
	a.Messages = upsertTailSystemMessage(a.Messages, todoMarker, &msg)
}

// removeSystemMessagesWithMarker 删除所有含 marker 的 system 消息（保留 Messages[0] 静态系统提示）。
// 用于待办清单清空的场景：空清单 = 不再提醒，历史里的旧副本也应一并移除。
func removeSystemMessagesWithMarker(msgs []Message, marker string) []Message {
	out := make([]Message, 0, len(msgs))
	for i, m := range msgs {
		if i > 0 && m.Role == "system" && strings.Contains(m.Message, marker) {
			continue
		}
		out = append(out, m)
	}
	return out
}
