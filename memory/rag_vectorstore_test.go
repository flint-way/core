package memory

import (
	"context"
	"strings"
	"testing"
)

type fakeEmbedder struct{}

func (f *fakeEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		low := strings.ToLower(t)
		switch {
		case strings.Contains(low, "cron") || strings.Contains(low, "schedule"):
			out[i] = []float32{1, 0, 0}
		case strings.Contains(low, "security") || strings.Contains(low, "policy"):
			out[i] = []float32{0, 1, 0}
		default:
			out[i] = []float32{0, 0, 1}
		}
	}
	return out, nil
}

func TestVectorStoreIncrementalAndSearch(t *testing.T) {
	ctx := context.Background()
	rag := NewRAGStore(&fakeEmbedder{})
	vs := NewInMemoryVectorStore()
	rag.SetVectorStore(vs)

	n, err := rag.AddDocument(ctx, "notes/cron.md", "Flintway scheduler supports cron expressions and intervals.")
	if err != nil || n == 0 {
		t.Fatalf("AddDocument cron failed: n=%d err=%v", n, err)
	}
	if _, err := rag.AddDocument(ctx, "notes/policy.md", "Policy firewall enforces L0 to L3 tiers."); err != nil {
		t.Fatalf("AddDocument policy failed: %v", err)
	}
	if rag.ChunkCount() != 2 {
		t.Fatalf("expected 2 chunks, got %d", rag.ChunkCount())
	}

	chunks, scores, err := rag.Search(ctx, "how does schedule work?", 2)
	if err != nil || len(chunks) == 0 {
		t.Fatalf("Search failed: err=%v len=%d", err, len(chunks))
	}
	if chunks[0].Source != "notes/cron.md" || scores[0] < 0.99 {
		t.Fatalf("expected notes/cron.md top hit, got %s (score %.2f)", chunks[0].Source, scores[0])
	}

	// Idempotent update on same source replaces old chunks
	if _, err := rag.AddDocument(ctx, "notes/cron.md", "Updated cron note.\n\nSecond paragraph about cron."); err != nil {
		t.Fatalf("re-index failed: %v", err)
	}
	if rag.ChunkCount() != 3 {
		t.Fatalf("expected 3 chunks after idempotent update, got %d", rag.ChunkCount())
	}

	if err := rag.RemoveSource(ctx, "notes/policy.md"); err != nil {
		t.Fatalf("RemoveSource failed: %v", err)
	}
	if rag.ChunkCount() != 2 {
		t.Fatalf("expected 2 chunks after removal, got %d", rag.ChunkCount())
	}
}

func TestRAGIncrementalTFIDFFallback(t *testing.T) {
	ctx := context.Background()
	rag := NewRAGStore(nil)
	vs := NewInMemoryVectorStore()
	rag.SetVectorStore(vs)

	if _, err := rag.AddDocument(ctx, "a.md", "Flintway desktop mica window and tray"); err != nil {
		t.Fatal(err)
	}
	if _, err := rag.AddDocument(ctx, "b.md", "Go module workspace isolation"); err != nil {
		t.Fatal(err)
	}

	chunks, _, err := rag.Search(ctx, "mica tray", 2)
	if err != nil || len(chunks) == 0 {
		t.Fatalf("TF-IDF fallback search failed: err=%v", err)
	}
	if chunks[0].Source != "a.md" {
		t.Fatalf("expected a.md, got %s", chunks[0].Source)
	}
}
