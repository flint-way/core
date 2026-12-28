package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/flint-way/core/memory"
	"github.com/flint-way/core/types"
)

func TestAgentModelStore_ZeroDiskIOWhenPathEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]string{
					{"id": "remote-model-1"},
					{"id": "remote-model-2"},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	ag, err := New(
		WithEndpoint(srv.URL, "default-key"),
		WithModel("default-model"),
	)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	if err := ag.SaveModels(); err == nil {
		t.Fatal("expected SaveModels to fail when modelStorePath is empty")
	}

	if err := ag.AddModel(ModelEndpoint{
		Model:   "custom-model",
		BaseURL: "https://custom.example/v1",
		APIKey:  "custom-secret",
	}); err != nil {
		t.Fatalf("AddModel failed: %v", err)
	}

	if err := ag.SetModel("custom-model"); err != nil {
		t.Fatalf("SetModel failed: %v", err)
	}
	if ag.BaseUrl != "https://custom.example/v1" || ag.ApiKey != "custom-secret" {
		t.Fatalf("expected custom endpoint applied, got BaseUrl=%q ApiKey=%q", ag.BaseUrl, ag.ApiKey)
	}

	grp, err := ag.UpsertModelGroup(ModelGroup{
		ID:      "grp_1",
		Name:    "Provider 1",
		BaseURL: "https://provider1.example/v1",
		APIKey:  "p1-secret",
		Models:  []string{"p1-chat"},
	})
	if err != nil {
		t.Fatalf("UpsertModelGroup failed: %v", err)
	}

	synced, err := ag.SyncRemoteModels(context.Background())
	if err != nil {
		t.Fatalf("SyncRemoteModels failed: %v", err)
	}
	if len(synced) < 4 {
		t.Fatalf("expected synced models to include remote models, got %v", synced)
	}

	if !ag.RemoveModel("remote-model-2") {
		t.Fatal("expected RemoveModel(remote-model-2) to return true")
	}
	if err := ag.DeleteModelGroup(grp.ID); err != nil {
		t.Fatalf("DeleteModelGroup failed: %v", err)
	}

	if err := ag.SaveModels(); err == nil {
		t.Fatal("expected modelStorePath to remain empty after all model operations")
	}
}

func TestAgentModelStore_ExportImportRoundtrip(t *testing.T) {
	ag1, err := New(
		WithEndpoint("https://default.example/v1", "default-key"),
		WithModel("base-model"),
	)
	if err != nil {
		t.Fatalf("New ag1 failed: %v", err)
	}

	if _, err := ag1.UpsertModelGroup(ModelGroup{
		ID:      "grp_ds",
		Name:    "DeepSeek",
		BaseURL: "https://api.deepseek.com",
		APIKey:  "sk-ds-secret",
		Models:  []string{"deepseek-chat", "deepseek-reasoner"},
	}); err != nil {
		t.Fatalf("UpsertModelGroup ds failed: %v", err)
	}
	if _, err := ag1.UpsertModelGroup(ModelGroup{
		ID:      "grp_or",
		Name:    "OpenRouter",
		BaseURL: "https://openrouter.ai/api",
		APIKey:  "sk-or-secret",
		Models:  []string{"anthropic/claude-3.7-sonnet"},
	}); err != nil {
		t.Fatalf("UpsertModelGroup or failed: %v", err)
	}
	if err := ag1.AddModel(ModelEndpoint{
		Model:   "standalone-model",
		BaseURL: "https://standalone.example",
		APIKey:  "sk-standalone",
	}); err != nil {
		t.Fatalf("AddModel failed: %v", err)
	}
	if err := ag1.SetModel("deepseek-chat"); err != nil {
		t.Fatalf("SetModel failed: %v", err)
	}

	exported := ag1.ExportModelStoreData()
	if exported.Current != "deepseek-chat" {
		t.Fatalf("exported.Current = %q, want %q", exported.Current, "deepseek-chat")
	}
	if len(exported.Groups) != 2 {
		t.Fatalf("expected 2 exported groups, got %d", len(exported.Groups))
	}
	if exported.Groups[0].APIKey != "sk-ds-secret" || exported.Groups[1].APIKey != "sk-or-secret" {
		t.Fatalf("expected exported groups to preserve APIKey, got %+v", exported.Groups)
	}

	// Hydrate a second agent with different defaults and verify zero disk path.
	ag2, err := New(
		WithEndpoint("https://fallback.example/v1", "fallback-key"),
	)
	if err != nil {
		t.Fatalf("New ag2 failed: %v", err)
	}
	if err := ag2.ImportModelStoreData(exported); err != nil {
		t.Fatalf("ImportModelStoreData failed: %v", err)
	}

	if ag2.Model != "deepseek-chat" {
		t.Fatalf("ag2.Model = %q, want %q", ag2.Model, "deepseek-chat")
	}
	if ag2.BaseUrl != "https://api.deepseek.com" || ag2.ApiKey != "sk-ds-secret" {
		t.Fatalf("ag2 active endpoint mismatch: BaseUrl=%q ApiKey=%q", ag2.BaseUrl, ag2.ApiKey)
	}
	if err := ag2.SaveModels(); err == nil {
		t.Fatal("expected SaveModels to fail on ag2 (modelStorePath must stay empty)")
	}

	groups2 := ag2.GetModelGroups()
	if len(groups2) != 2 || !groups2[0].HasAPIKey || groups2[0].APIKey != "" {
		t.Fatalf("ag2.GetModelGroups mismatch: %+v", groups2)
	}

	// Switching to another imported group's model updates endpoint.
	if err := ag2.SetModel("anthropic/claude-3.7-sonnet"); err != nil {
		t.Fatalf("ag2.SetModel openrouter failed: %v", err)
	}
	if ag2.BaseUrl != "https://openrouter.ai/api" || ag2.ApiKey != "sk-or-secret" {
		t.Fatalf("ag2 openrouter endpoint mismatch: BaseUrl=%q ApiKey=%q", ag2.BaseUrl, ag2.ApiKey)
	}

	// Switching to a model without custom endpoint falls back to ag2's default endpoint.
	if err := ag2.SetModel("base-model"); err != nil {
		t.Fatalf("ag2.SetModel base-model failed: %v", err)
	}
	if ag2.BaseUrl != "https://fallback.example/v1" || ag2.ApiKey != "fallback-key" {
		t.Fatalf("ag2 fallback endpoint mismatch: BaseUrl=%q ApiKey=%q", ag2.BaseUrl, ag2.ApiKey)
	}

	// Concurrent ExportModelStoreData + GetModelGroups smoke check.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			snap := ag2.ExportModelStoreData()
			if len(snap.Groups) != 2 {
				t.Errorf("concurrent export groups = %d, want 2", len(snap.Groups))
			}
			_ = ag2.GetModelGroups()
		}()
	}
	wg.Wait()
}

func TestAgentInMemoryStoreCallbacksAndLifecycle(t *testing.T) {
	store := memory.NewInMemoryMemoryStore()
	fixedTime := time.Date(2025, 4, 10, 9, 0, 0, 0, time.UTC)

	saveCalls := 0
	store.OnSave = func(s *memory.Session) {
		saveCalls++
		// Re-entrant read and write inside OnSave must not deadlock.
		_, _ = store.Get(s.ID)
		_ = store.List()
		s.Title = "mutated-in-callback"
		if saveCalls == 1 {
			_ = store.UpdateTitle(s.ID, "reentrant-renamed")
		}
	}

	deleteCalls := 0
	store.OnDelete = func(id string) {
		deleteCalls++
		_ = store.List()
	}

	store.LoadSession(&memory.Session{
		ID:        "hydrated_1",
		Title:     "Hydrated",
		CreatedAt: fixedTime,
		UpdatedAt: fixedTime,
		Messages:  []types.Message{{Role: "user", Message: "hi"}},
	})
	if saveCalls != 0 {
		t.Fatalf("LoadSession should not invoke OnSave, got %d", saveCalls)
	}

	errCh := make(chan error, 1)
	go func() {
		if err := store.UpdateTitle("hydrated_1", "Renamed"); err != nil {
			errCh <- err
			return
		}
		got, ok := store.Get("hydrated_1")
		if !ok {
			errCh <- fmt.Errorf("hydrated_1 missing")
			return
		}
		if got.Title != "reentrant-renamed" {
			errCh <- fmt.Errorf("Title = %q, want %q", got.Title, "reentrant-renamed")
			return
		}
		if !got.UpdatedAt.Equal(fixedTime) {
			errCh <- fmt.Errorf("UpdatedAt changed: got %v, want %v", got.UpdatedAt, fixedTime)
			return
		}
		if err := store.Delete("hydrated_1"); err != nil {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("deadlock detected in MemoryStore callbacks")
	}

	if deleteCalls != 1 {
		t.Fatalf("deleteCalls = %d, want 1", deleteCalls)
	}
}
