// Package 级说明：本文件实现轻量级 RAG（检索增强生成）。
// 设计要点：
//  1. chunk 按段落 + 字节上限切分，避免把整篇文档塞进上下文。
//  2. EmbeddingService 接口解耦：默认走 OpenAI 兼容 /v1/embeddings，
//     拿不到向量时自动退化为 TF-IDF 余弦检索，保证离线可用。
//  3. 检索结果以 system 消息注入，保证模型能引用来源。
package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/log"
)

// DocumentChunk 文档切分后的最小单元
type DocumentChunk struct {
	ID        string    `json:"id"`
	Source    string    `json:"source"` // 来源文件路径
	Text      string    `json:"text"`
	Embedding []float32 `json:"embedding,omitempty"`
	Index     int       `json:"index"` // 在源文件中的段落序号
}

// EmbeddingService 向量服务接口
type EmbeddingService interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// OpenAIEmbeddingService OpenAI 兼容的 embedding 服务（复用 Agent 的 BaseURL/APIKey）
type OpenAIEmbeddingService struct {
	BaseURL string
	APIKey  string
	Model   string
	Client  *http.Client
}

// NewOpenAIEmbeddingService 从环境变量构造 Embedding 服务。
// 支持 EMBEDDING_BASE_URL、EMBEDDING_API_KEY 与 EMBEDDING_MODEL（默认 text-embedding-3-small）；
// 当指定 EMBEDDING_BASE_URL 时，仅使用 EMBEDDING_API_KEY，不回退主模型 apiKey 以避免凭据泄露。
func NewOpenAIEmbeddingService(baseURL, apiKey string) *OpenAIEmbeddingService {
	embBaseURL := strings.TrimSpace(os.Getenv("EMBEDDING_BASE_URL"))
	embAPIKey := strings.TrimSpace(os.Getenv("EMBEDDING_API_KEY"))
	model := strings.TrimSpace(os.Getenv("EMBEDDING_MODEL"))
	if model == "" {
		model = "text-embedding-3-small"
	}

	resolvedBaseURL := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	resolvedAPIKey := apiKey
	if embBaseURL != "" {
		resolvedBaseURL = strings.TrimRight(embBaseURL, "/")
		resolvedAPIKey = embAPIKey
	} else if embAPIKey != "" {
		resolvedAPIKey = embAPIKey
	}

	return &OpenAIEmbeddingService{
		BaseURL: resolvedBaseURL,
		APIKey:  resolvedAPIKey,
		Model:   model,
		Client:  &http.Client{Timeout: 30 * time.Second},
	}
}

type EmbeddingRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type EmbeddingResponse struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func (s *OpenAIEmbeddingService) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	if s.Model == "" || s.BaseURL == "" {
		return nil, fmt.Errorf("embedding 服务未配置（EMBEDDING_MODEL/BASE_URL 为空）")
	}
	body, err := json.Marshal(EmbeddingRequest{Model: s.Model, Input: texts})
	if err != nil {
		return nil, fmt.Errorf("序列化 embedding 请求失败: %w", err)
	}
	url := buildOpenAIEndpoint(s.BaseURL, "/v1/embeddings")
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("创建 embedding 请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if s.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.APIKey)
	}
	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embedding 请求失败: %w", err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("读取 embedding 响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("embedding 服务返回 %d: %s", resp.StatusCode, truncate(string(respBody), 200))
	}
	var er EmbeddingResponse
	if err := json.Unmarshal(respBody, &er); err != nil {
		return nil, fmt.Errorf("解析 embedding 响应失败: %w", err)
	}
	if er.Error != nil && er.Error.Message != "" {
		return nil, fmt.Errorf("embedding 服务报错: %s", er.Error.Message)
	}
	out := make([][]float32, len(texts))
	for _, d := range er.Data {
		if d.Index >= 0 && d.Index < len(out) {
			out[d.Index] = d.Embedding
		}
	}
	for i, v := range out {
		if len(v) == 0 {
			return nil, fmt.Errorf("embedding 响应缺少第 %d 条向量", i)
		}
	}
	return out, nil
}

// RAGStore 文档知识库：切分 + 向量/TF-IDF 检索（并发读写安全）
type RAGStore struct {
	mu       sync.RWMutex
	Chunks   []DocumentChunk
	Embedder EmbeddingService // 可为 nil，退化为 TF-IDF
	UseTFIDF bool             // true 时强制 TF-IDF（离线调试用）
	store    VectorStore      // 可插拔外部向量存储（nil 时使用内置切片）
	// TF-IDF 索引（懒构建）
	tfidfIndex map[string]map[int]float64 // term -> chunkIdx -> tfidf
	idf        map[string]float64
	vocab      []string
}

// SetVectorStore 注入可插拔向量存储适配器。
func (r *RAGStore) SetVectorStore(store VectorStore) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.store = store
	r.tfidfIndex = nil
	r.mu.Unlock()
}

// ChunkCount 线程安全地返回当前已加载的文档切片数量。
func (r *RAGStore) ChunkCount() int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	store := r.store
	cnt := len(r.Chunks)
	r.mu.RUnlock()
	if store != nil {
		return store.Count()
	}
	return cnt
}

const (
	ragChunkMaxBytes  = 800  // 单块上限（字节），中文约 266 字
	ragTopK           = 3    // 默认返回条数
	ragMinVectorScore = 0.25 // 向量检索最低余弦相似度阈值
	ragMinTFIDFScore  = 0.0  // TF-IDF 最低得分阈值（严格大于 0）
)

// NewRAGStore 构造知识库。embedder 可传 nil。
func NewRAGStore(embedder EmbeddingService) *RAGStore {
	return &RAGStore{Embedder: embedder}
}

// LoadDirectory 递归读取目录下 .txt/.md 文件并建索引
func (r *RAGStore) LoadDirectory(ctx context.Context, dir string) (int, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return 0, fmt.Errorf("知识库目录不存在: %s", dir)
	}
	if !info.IsDir() {
		return 0, fmt.Errorf("知识库路径不是目录: %s", dir)
	}
	var files []string
	err = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		if ext == ".txt" || ext == ".md" {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("遍历知识库目录失败: %w", err)
	}
	sort.Strings(files)

	r.mu.RLock()
	embedder := r.Embedder
	useTFIDF := r.UseTFIDF
	r.mu.RUnlock()

	tmp := &RAGStore{
		Embedder: embedder,
		UseTFIDF: useTFIDF,
	}
	added := 0
	for _, f := range files {
		text, err := os.ReadFile(f)
		if err != nil {
			log.Warn("读取知识文档失败，已跳过", "file", f, "err", err)
			continue
		}
		chunks := ChunkText(string(text), f)
		tmp.Chunks = append(tmp.Chunks, chunks...)
		added += len(chunks)
	}

	// 尝试向量化（失败则退化 TF-IDF，不阻断启动）
	if embedder != nil && !useTFIDF && len(tmp.Chunks) > 0 {
		texts := make([]string, len(tmp.Chunks))
		for i, c := range tmp.Chunks {
			texts[i] = c.Text
		}
		vecs, err := embedder.Embed(ctx, texts)
		if err != nil {
			log.Warn("embedding 向量化失败，退化为 TF-IDF 检索", "err", err)
			tmp.buildTFIDF()
		} else {
			for i, v := range vecs {
				tmp.Chunks[i].Embedding = v
			}
			log.Info("知识库向量化完成", "chunks", len(tmp.Chunks))
		}
	} else {
		tmp.buildTFIDF()
	}

	r.mu.Lock()
	store := r.store
	r.Chunks = tmp.Chunks
	r.tfidfIndex = tmp.tfidfIndex
	r.idf = tmp.idf
	r.vocab = tmp.vocab
	r.mu.Unlock()
	if store != nil && len(tmp.Chunks) > 0 {
		if err := store.Upsert(ctx, tmp.Chunks); err != nil {
			return added, fmt.Errorf("写入向量存储失败: %w", err)
		}
	}
	return added, nil
}

// AddDocument 增量切分并索引单个文档（按 source 幂等覆盖旧切片）。
func (r *RAGStore) AddDocument(ctx context.Context, source, content string) (int, error) {
	if r == nil {
		return 0, fmt.Errorf("RAGStore 为空")
	}
	source = strings.TrimSpace(source)
	if source == "" {
		return 0, fmt.Errorf("source 不能为空")
	}
	chunks := ChunkText(content, source)

	r.mu.RLock()
	embedder := r.Embedder
	useTFIDF := r.UseTFIDF
	store := r.store
	r.mu.RUnlock()

	if embedder != nil && !useTFIDF && len(chunks) > 0 {
		texts := make([]string, len(chunks))
		for i, c := range chunks {
			texts[i] = c.Text
		}
		if vecs, err := embedder.Embed(ctx, texts); err == nil && len(vecs) == len(chunks) {
			for i, v := range vecs {
				chunks[i].Embedding = v
			}
		} else if err != nil {
			log.Warn("增量文档向量化失败，保留文本以便 TF-IDF 检索", "source", source, "err", err)
		}
	}

	if store != nil {
		if err := store.DeleteBySource(ctx, source); err != nil {
			return 0, fmt.Errorf("清理旧向量失败: %w", err)
		}
		if len(chunks) > 0 {
			if err := store.Upsert(ctx, chunks); err != nil {
				return 0, fmt.Errorf("写入向量存储失败: %w", err)
			}
		}
		r.mu.Lock()
		r.tfidfIndex = nil
		r.mu.Unlock()
		return len(chunks), nil
	}

	r.mu.Lock()
	filtered := make([]DocumentChunk, 0, len(r.Chunks)+len(chunks))
	for _, c := range r.Chunks {
		if c.Source != source {
			filtered = append(filtered, c)
		}
	}
	filtered = append(filtered, chunks...)
	r.Chunks = filtered
	r.tfidfIndex = nil
	r.mu.Unlock()
	return len(chunks), nil
}

// RemoveSource 按来源路径移除文档切片并使 TF-IDF 索引失效。
func (r *RAGStore) RemoveSource(ctx context.Context, source string) error {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	store := r.store
	r.mu.RUnlock()
	if store != nil {
		if err := store.DeleteBySource(ctx, source); err != nil {
			return err
		}
		r.mu.Lock()
		r.tfidfIndex = nil
		r.mu.Unlock()
		return nil
	}
	r.mu.Lock()
	filtered := make([]DocumentChunk, 0, len(r.Chunks))
	for _, c := range r.Chunks {
		if c.Source != source {
			filtered = append(filtered, c)
		}
	}
	r.Chunks = filtered
	r.tfidfIndex = nil
	r.mu.Unlock()
	return nil
}

// chunkText 按自然段切分，超长段落再按字节上限硬切
func ChunkText(content, source string) []DocumentChunk {
	paras := strings.Split(content, "\n\n")
	var chunks []DocumentChunk
	idx := 0
	for _, p := range paras {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		for len(p) > ragChunkMaxBytes {
			cut := ragChunkMaxBytes
			// 避免在 UTF-8 多字节中间切断
			for cut > 0 && p[cut]&0xC0 == 0x80 {
				cut--
			}
			chunks = append(chunks, DocumentChunk{
				ID:     fmt.Sprintf("%s#%d", source, idx),
				Source: source,
				Text:   strings.TrimSpace(p[:cut]),
				Index:  idx,
			})
			idx++
			p = strings.TrimSpace(p[cut:])
		}
		if p != "" {
			chunks = append(chunks, DocumentChunk{
				ID:     fmt.Sprintf("%s#%d", source, idx),
				Source: source,
				Text:   p,
				Index:  idx,
			})
			idx++
		}
	}
	return chunks
}

// tokenize 简单分词：英文小写单词 + 中文单字。足够轻量 RAG demo。
func Tokenize(text string) []string {
	text = strings.ToLower(text)
	var tokens []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			tokens = append(tokens, string(cur))
			cur = nil
		}
	}
	for _, r := range text {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			cur = append(cur, r)
		case r >= 0x4E00 && r <= 0x9FFF: // CJK
			flush()
			tokens = append(tokens, string(r))
		default:
			flush()
		}
	}
	flush()
	return tokens
}

func (r *RAGStore) buildTFIDF() {
	if len(r.Chunks) == 0 {
		return
	}
	df := make(map[string]int)
	for _, c := range r.Chunks {
		seen := make(map[string]bool)
		for _, t := range Tokenize(c.Text) {
			if !seen[t] {
				df[t]++
				seen[t] = true
			}
		}
	}
	n := float64(len(r.Chunks))
	r.idf = make(map[string]float64, len(df))
	r.tfidfIndex = make(map[string]map[int]float64)
	for term, freq := range df {
		r.idf[term] = math.Log((n+1)/(float64(freq)+1)) + 1
	}
	for i, c := range r.Chunks {
		tf := make(map[string]int)
		for _, t := range Tokenize(c.Text) {
			tf[t]++
		}
		total := float64(len(Tokenize(c.Text)))
		if total == 0 {
			continue
		}
		for term, cnt := range tf {
			if r.tfidfIndex[term] == nil {
				r.tfidfIndex[term] = make(map[int]float64)
			}
			r.tfidfIndex[term][i] = (float64(cnt) / total) * r.idf[term]
		}
	}
	log.Info("TF-IDF 索引构建完成", "chunks", len(r.Chunks), "vocab", len(r.idf))
}

func cosine(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// Search 检索最相关 chunk。向量可用时走余弦，否则 TF-IDF。
func (r *RAGStore) Search(ctx context.Context, query string, topK int) ([]DocumentChunk, []float64, error) {
	r.mu.RLock()
	chunks := r.Chunks
	store := r.store
	embedder := r.Embedder
	useTFIDF := r.UseTFIDF
	r.mu.RUnlock()

	if store != nil {
		chunks = store.AllChunks()
	}
	if len(chunks) == 0 {
		return nil, nil, fmt.Errorf("知识库为空，请先 LoadDirectory 或 AddDocument")
	}
	if topK <= 0 {
		topK = ragTopK
	}
	hasVec := len(chunks[0].Embedding) > 0

	if hasVec && !useTFIDF && embedder != nil {
		vecs, err := embedder.Embed(ctx, []string{query})
		if err == nil && len(vecs) == 1 {
			qv := vecs[0]
			if store != nil {
				return store.Search(ctx, qv, topK, ragMinVectorScore)
			}
			type scored struct {
				chunk DocumentChunk
				score float64
			}
			var all []scored
			for _, c := range chunks {
				sc := cosine(qv, c.Embedding)
				if sc >= ragMinVectorScore {
					all = append(all, scored{c, sc})
				}
			}
			sort.Slice(all, func(i, j int) bool { return all[i].score > all[j].score })
			n := topK
			if n > len(all) {
				n = len(all)
			}
			out := make([]DocumentChunk, n)
			scores := make([]float64, n)
			for i := 0; i < n; i++ {
				out[i] = all[i].chunk
				scores[i] = all[i].score
			}
			return out, scores, nil
		}
		log.Warn("查询向量化失败，退化为 TF-IDF 检索", "err", err)
	}

	// TF-IDF 退化路径（懒构建时升级写锁）
	r.mu.RLock()
	needBuild := r.tfidfIndex == nil
	r.mu.RUnlock()
	if needBuild {
		r.mu.Lock()
		if r.tfidfIndex == nil {
			if r.store != nil {
				r.Chunks = r.store.AllChunks()
			}
			r.buildTFIDF()
		}
		r.mu.Unlock()
	}

	qTokens := Tokenize(query)
	scores := make(map[int]float64)
	r.mu.RLock()
	curChunks := r.Chunks
	for _, t := range qTokens {
		idf, ok := r.idf[t]
		if !ok {
			continue
		}
		_ = idf
		for idx, w := range r.tfidfIndex[t] {
			scores[idx] += w
		}
	}
	r.mu.RUnlock()

	type scored struct {
		chunk DocumentChunk
		score float64
	}
	var all []scored
	for idx, s := range scores {
		if s > ragMinTFIDFScore && idx >= 0 && idx < len(curChunks) {
			all = append(all, scored{curChunks[idx], s})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].score > all[j].score })
	n := topK
	if n > len(all) {
		n = len(all)
	}
	out := make([]DocumentChunk, n)
	outScores := make([]float64, n)
	for i := 0; i < n; i++ {
		out[i] = all[i].chunk
		outScores[i] = all[i].score
	}
	return out, outScores, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func buildOpenAIEndpoint(baseURL, path string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if strings.HasSuffix(strings.ToLower(base), "/v1") && strings.HasPrefix(strings.ToLower(path), "/v1/") {
		path = path[3:]
	}
	return base + path
}

const RagTopK = 3
