package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestAgentReasoningAndRunExportedToOTLP(t *testing.T) {
	var mu sync.Mutex
	var spanNames []string
	var traceIDs = map[string]bool{}

	otlpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded struct {
			ResourceSpans []struct {
				ScopeSpans []struct {
					Spans []struct {
						TraceID string `json:"traceId"`
						Name    string `json:"name"`
					} `json:"spans"`
				} `json:"scopeSpans"`
			} `json:"resourceSpans"`
		}
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Errorf("invalid OTLP payload: %v", err)
		}
		mu.Lock()
		for _, rs := range decoded.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				for _, sp := range ss.Spans {
					spanNames = append(spanNames, sp.Name)
					traceIDs[sp.TraceID] = true
				}
			}
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer otlpSrv.Close()

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"Step 1: analyze query.\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Final answer.\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer llmSrv.Close()

	a := newTestAgent(t)
	a.BaseUrl = llmSrv.URL
	cfg := DefaultOTLPConfig(otlpSrv.URL)
	cfg.FlushInterval = 20 * time.Millisecond
	if err := a.EnableOTLP(cfg); err != nil {
		t.Fatalf("EnableOTLP failed: %v", err)
	}
	defer a.Close()

	out, err := a.Run(context.Background(), "explain reasoning")
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if out != "Final answer." {
		t.Fatalf("unexpected output: %q", out)
	}
	if err := a.FlushOTLP(context.Background()); err != nil {
		t.Fatalf("FlushOTLP failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	has := map[string]bool{}
	for _, n := range spanNames {
		has[n] = true
	}
	for _, want := range []string{"gen_ai.chat", "gen_ai.reasoning", "flintway.run"} {
		if !has[want] {
			t.Fatalf("missing expected span %q in %v", want, spanNames)
		}
	}
	if len(traceIDs) != 1 {
		t.Fatalf("expected all spans in one run to share 1 traceId, got %v", traceIDs)
	}
}
