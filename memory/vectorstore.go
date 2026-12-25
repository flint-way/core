package memory

import (
	"context"
	"sort"
	"sync"
)

// VectorStore 定义可插拔的向量存储与检索契约，供大容量知识库适配器接入。
type VectorStore interface {
	Upsert(ctx context.Context, chunks []DocumentChunk) error
	DeleteBySource(ctx context.Context, source string) error
	Search(ctx context.Context, queryVec []float32, topK int, minScore float64) ([]DocumentChunk, []float64, error)
	Count() int
	AllChunks() []DocumentChunk
}

// InMemoryVectorStore 是线程安全的默认内存向量存储实现。
type InMemoryVectorStore struct {
	mu     sync.RWMutex
	chunks []DocumentChunk
	byID   map[string]int
}

// NewInMemoryVectorStore 创建内存向量存储实例。
func NewInMemoryVectorStore() *InMemoryVectorStore {
	return &InMemoryVectorStore{
		byID: make(map[string]int),
	}
}

func (s *InMemoryVectorStore) Upsert(_ context.Context, chunks []DocumentChunk) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byID == nil {
		s.byID = make(map[string]int)
	}
	for _, c := range chunks {
		if idx, ok := s.byID[c.ID]; ok && c.ID != "" && idx < len(s.chunks) {
			s.chunks[idx] = c
			continue
		}
		if c.ID != "" {
			s.byID[c.ID] = len(s.chunks)
		}
		s.chunks = append(s.chunks, c)
	}
	return nil
}

func (s *InMemoryVectorStore) DeleteBySource(_ context.Context, source string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	filtered := make([]DocumentChunk, 0, len(s.chunks))
	s.byID = make(map[string]int, len(s.chunks))
	for _, c := range s.chunks {
		if c.Source == source {
			continue
		}
		if c.ID != "" {
			s.byID[c.ID] = len(filtered)
		}
		filtered = append(filtered, c)
	}
	s.chunks = filtered
	return nil
}

func (s *InMemoryVectorStore) Search(_ context.Context, queryVec []float32, topK int, minScore float64) ([]DocumentChunk, []float64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	type scored struct {
		chunk DocumentChunk
		score float64
	}
	var all []scored
	for _, c := range s.chunks {
		if len(c.Embedding) == 0 {
			continue
		}
		sc := cosine(queryVec, c.Embedding)
		if sc >= minScore {
			all = append(all, scored{chunk: c, score: sc})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].score > all[j].score })
	if topK > 0 && len(all) > topK {
		all = all[:topK]
	}
	out := make([]DocumentChunk, len(all))
	scores := make([]float64, len(all))
	for i, item := range all {
		out[i] = item.chunk
		scores[i] = item.score
	}
	return out, scores, nil
}

func (s *InMemoryVectorStore) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.chunks)
}

func (s *InMemoryVectorStore) AllChunks() []DocumentChunk {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]DocumentChunk, len(s.chunks))
	copy(out, s.chunks)
	return out
}
