package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestModelGroupsLifecycle(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" && r.Header.Get("Authorization") == "Bearer secret-key" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]string{
					{"id": "deepseek-chat"},
					{"id": "deepseek-reasoner"},
				},
			})
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()

	ag := NewAgent()
	storePath := filepath.Join(t.TempDir(), "models.json")
	if err := ag.EnableModelStore(storePath); err != nil {
		t.Fatalf("EnableModelStore: %v", err)
	}

	grp, err := ag.UpsertModelGroup(ModelGroup{
		Name:    "DeepSeek",
		BaseURL: srv.URL,
		APIKey:  "secret-key",
		Models:  []string{"deepseek-chat"},
	})
	if err != nil {
		t.Fatalf("UpsertModelGroup: %v", err)
	}
	if grp.APIKey != "" || !grp.HasAPIKey {
		t.Fatalf("expected redacted APIKey with HasAPIKey=true, got %+v", grp)
	}

	updated, err := ag.UpsertModelGroup(ModelGroup{
		ID:      grp.ID,
		Name:    "DeepSeek Pro",
		BaseURL: srv.URL,
		Models:  []string{"deepseek-chat", "deepseek-reasoner"},
	})
	if err != nil {
		t.Fatalf("UpsertModelGroup update: %v", err)
	}
	if !updated.HasAPIKey || len(updated.Models) != 2 {
		t.Fatalf("expected preserved key and 2 models, got %+v", updated)
	}

	remote, err := ag.FetchModelGroupRemote(context.Background(), grp.ID)
	if err != nil || len(remote) != 2 {
		t.Fatalf("FetchModelGroupRemote failed: err=%v remote=%v", err, remote)
	}

	ag2 := NewAgent()
	if err := ag2.EnableModelStore(storePath); err != nil {
		t.Fatalf("reload EnableModelStore: %v", err)
	}
	groups := ag2.GetModelGroups()
	if len(groups) != 1 || groups[0].Name != "DeepSeek Pro" || !groups[0].HasAPIKey {
		t.Fatalf("reloaded groups mismatch: %+v", groups)
	}

	if err := ag.DeleteModelGroup(grp.ID); err != nil {
		t.Fatalf("DeleteModelGroup: %v", err)
	}
	if len(ag.GetModelGroups()) != 0 {
		t.Fatalf("expected 0 groups after delete")
	}
}
