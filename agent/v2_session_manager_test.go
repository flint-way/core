package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flint-way/core/provider"
	"github.com/flint-way/core/store/sqlite"
)

func TestV2SessionManagerConcurrentIsolationAndSQLiteRestore(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "sessions.db")

	// Mock LLM：每次请求延迟 120ms 并回显最后一条 user 消息，验证两会话真正并发
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		lastUser := ""
		for _, m := range req.Messages {
			if m.Role == "user" {
				lastUser = m.Content
			}
		}
		time.Sleep(120 * time.Millisecond)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"reply:%s\"}}]}\n\n", lastUser)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	st1, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	sharedProv := provider.NewOpenAI(provider.OpenAIConfig{BaseURL: srv.URL, APIKey: "k"})

	sm1, err := NewSessionManager(SessionManagerConfig{
		Stores: st1.Bundle(),
		Factory: func(_ context.Context, _ string) (*Agent, error) {
			return New(
				WithModel("gpt-5"),
				WithProviders(sharedProv),
				WithPermissionMode(PermissionAsk),
			)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := sm1.Create(ctx, "sess-A", "Session A"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sm1.Create(ctx, "sess-B", "Session B"); err != nil {
		t.Fatal(err)
	}

	// 验证权限白名单隔离
	agA, _ := sm1.GetOrLoad(ctx, "sess-A")
	agB, _ := sm1.GetOrLoad(ctx, "sess-B")
	agA.AllowToolForSession("bash")
	if agB.isSessionAllowed("bash") {
		t.Fatalf("sess-B should not inherit sess-A permission allowlist")
	}

	// 并发运行两个会话，验证总耗时 < 串行 240ms
	start := time.Now()
	var wg sync.WaitGroup
	var outA, outB string
	var errA, errB error

	wg.Add(2)
	go func() {
		defer wg.Done()
		outA, errA = sm1.RunStream(ctx, "sess-A", "hello-A", nil)
	}()
	go func() {
		defer wg.Done()
		outB, errB = sm1.RunStream(ctx, "sess-B", "hello-B", nil)
	}()
	wg.Wait()
	elapsed := time.Since(start)

	if errA != nil || errB != nil {
		t.Fatalf("concurrent runs failed: errA=%v errB=%v", errA, errB)
	}
	if outA != "reply:hello-A" || outB != "reply:hello-B" {
		t.Fatalf("unexpected outputs: outA=%q outB=%q", outA, outB)
	}
	if elapsed >= 230*time.Millisecond {
		t.Fatalf("expected concurrent execution (<230ms), took %v", elapsed)
	}

	if err := sm1.Close(); err != nil {
		t.Fatalf("sm1.Close: %v", err)
	}

	// 重启并新建 SessionManager，从 SQLite 恢复 sess-A 历史消息
	st2, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	sm2, err := NewSessionManager(SessionManagerConfig{
		Stores: st2.Bundle(),
		Factory: func(_ context.Context, _ string) (*Agent, error) {
			return New(WithModel("gpt-5"), WithProviders(sharedProv))
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sm2.Close()

	restoredA, err := sm2.GetOrLoad(ctx, "sess-A")
	if err != nil {
		t.Fatalf("GetOrLoad sess-A: %v", err)
	}
	foundHelloA := false
	for _, m := range restoredA.Messages {
		if m.Role == "user" && strings.Contains(m.Message, "hello-A") {
			foundHelloA = true
		}
		if m.Role == "user" && strings.Contains(m.Message, "hello-B") {
			t.Fatalf("sess-A leaked sess-B message: %+v", m)
		}
	}
	if !foundHelloA {
		t.Fatalf("expected sess-A history restored from SQLite, got %+v", restoredA.Messages)
	}
}
