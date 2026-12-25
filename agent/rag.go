package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/charmbracelet/log"
	"github.com/flint-way/core/memory"
	"github.com/flint-way/core/tool"
)

type DocumentChunk = memory.DocumentChunk
type EmbeddingService = memory.EmbeddingService
type OpenAIEmbeddingService = memory.OpenAIEmbeddingService
type RAGStore = memory.RAGStore
type embeddingRequest = memory.EmbeddingRequest
type embeddingResponse = memory.EmbeddingResponse

type VectorStore = memory.VectorStore

var (
	NewOpenAIEmbeddingService = memory.NewOpenAIEmbeddingService
	NewRAGStore               = memory.NewRAGStore
	NewInMemoryVectorStore    = memory.NewInMemoryVectorStore
	chunkText                 = memory.ChunkText
	tokenize                  = memory.Tokenize
)

// SetRAGVectorStore 为当前 Agent 的 RAGStore 注入自定义或内存 VectorStore。
func (a *Agent) SetRAGVectorStore(store VectorStore) {
	a.ragMu.Lock()
	if a.RAGStore == nil {
		a.RAGStore = NewRAGStore(nil)
	}
	rag := a.RAGStore
	a.ragMu.Unlock()
	rag.SetVectorStore(store)
}

// AddRAGDocument 增量索引单个文档内容（按 source 幂等更新）。
func (a *Agent) AddRAGDocument(ctx context.Context, source, content string) (int, error) {
	a.ragMu.Lock()
	if a.RAGStore == nil {
		a.RAGStore = NewRAGStore(nil)
	}
	rag := a.RAGStore
	a.ragMu.Unlock()
	return rag.AddDocument(ctx, source, content)
}

// RemoveRAGSource 按来源移除 RAG 文档切片。
func (a *Agent) RemoveRAGSource(ctx context.Context, source string) error {
	a.ragMu.RLock()
	rag := a.RAGStore
	a.ragMu.RUnlock()
	if rag == nil {
		return nil
	}
	return rag.RemoveSource(ctx, source)
}

const ragTopK = memory.RagTopK

// RetrieveAndInject 检索并把结果以 system 消息形式追加到当前尾部（保持历史前缀不变以利于 Prompt Cache）。
func (a *Agent) RetrieveAndInject(ctx context.Context, query string) int {
	a.ragMu.RLock()
	store := a.RAGStore
	a.ragMu.RUnlock()
	if store == nil || store.ChunkCount() == 0 {
		return 0
	}
	chunks, scores, err := store.Search(ctx, query, ragTopK)
	if err != nil {
		log.Warn("RAG 检索失败，已跳过", "err", err)
		return 0
	}
	if len(chunks) == 0 {
		return 0
	}
	var b strings.Builder
	b.WriteString(ragInjectPrefix)
	b.WriteString("，请优先参考以下内容回答，并标注来源】\n")
	for i, c := range chunks {
		fmt.Fprintf(&b, "\n--- 来源 %d：%s（相关度 %.3f）---\n%s\n", i+1, c.Source, scores[i], c.Text)
	}
	ragMsg := Message{Role: "system", Message: b.String()}
	a.Messages = upsertTailSystemMessage(a.Messages, ragInjectPrefix, &ragMsg)
	log.Info("RAG 检索完成", "chunks", len(chunks))
	for i, c := range chunks {
		log.Info("  RAG 命中", "rank", i+1, "source", c.Source, "score", scores[i])
	}
	return len(chunks)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// SearchKnowledgeTool 把本地 RAG 知识库封装为按需调用的工具，避免每轮无脑硬塞上下文。
type SearchKnowledgeTool struct {
	agent *Agent
}

var _ tool.Tool = (*SearchKnowledgeTool)(nil)

func (s *SearchKnowledgeTool) Metadata() tool.ToolMetadata {
	return tool.ToolMetadata{Category: tool.CategoryRead, ReadOnly: true}
}

func (s *SearchKnowledgeTool) Definition() tool.ToolDefinition {
	return tool.ToolDefinition{
		Name:        "search_knowledge",
		Description: "检索本地知识库（knowledge 目录下的 .md/.txt 文档）。当用户问题涉及本地项目规范、文档资料或需要依据知识库作答时调用。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{
					"type":        "string",
					"description": "检索关键词或自然语言问题",
				},
				"top_k": map[string]any{
					"type":        "integer",
					"description": "返回最相关的片段数，默认 3，最大 8",
				},
			},
			"required": []string{"query"},
		},
	}
}

func (s *SearchKnowledgeTool) Execute(ctx context.Context, argument string) (string, error) {
	var args struct {
		Query string `json:"query"`
		TopK  int    `json:"top_k,omitempty"`
	}
	if err := json.Unmarshal([]byte(argument), &args); err != nil {
		return "", fmt.Errorf("参数解析失败: %w", err)
	}
	args.Query = strings.TrimSpace(args.Query)
	if args.Query == "" {
		return "", fmt.Errorf("query 不能为空")
	}
	var store *RAGStore
	if s.agent != nil {
		s.agent.ragMu.RLock()
		store = s.agent.RAGStore
		s.agent.ragMu.RUnlock()
	}
	if store == nil || store.ChunkCount() == 0 {
		return "当前未加载任何本地知识库文档。", nil
	}
	topK := args.TopK
	if topK <= 0 {
		topK = ragTopK
	}
	if topK > 8 {
		topK = 8
	}
	chunks, scores, err := store.Search(ctx, args.Query, topK)
	if err != nil {
		return "", err
	}
	if len(chunks) == 0 {
		return "知识库中未检索到与该问题足够相关的片段。", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "检索到 %d 条本地知识库片段（请标注来源）：\n", len(chunks))
	for i, c := range chunks {
		fmt.Fprintf(&b, "\n--- 来源 %d：%s（相关度 %.3f）---\n%s\n", i+1, c.Source, scores[i], c.Text)
	}
	return b.String(), nil
}
