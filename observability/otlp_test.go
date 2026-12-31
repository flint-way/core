package observability

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOTLPExporterExportsValidJSONHierarchyAndRedactsSecrets(t *testing.T) {
	var mu sync.Mutex
	var gotHeader string
	var payloads []otlpExportTraceRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/traces" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		var req otlpExportTraceRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("invalid OTLP JSON: %v", err)
		}
		mu.Lock()
		gotHeader = r.Header.Get("Authorization")
		payloads = append(payloads, req)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := DefaultOTLPConfig(srv.URL)
	cfg.ServiceName = "flintway-test"
	cfg.Headers = map[string]string{"Authorization": "Bearer test-otel-token"}
	cfg.BatchSize = 10
	cfg.FlushInterval = 50 * time.Millisecond

	exp, err := NewOTLPExporter(cfg)
	if err != nil {
		t.Fatalf("NewOTLPExporter failed: %v", err)
	}
	defer exp.Close()

	now := time.Now()
	exp.Record(TraceEvent{
		Timestamp: now,
		RunID:     "run-42",
		Step:      1,
		Type:      "reasoning",
		Model:     "gpt-test",
		Detail:    "Checking token sk-supersecretkey123456 before editing.",
		Status:    "ok",
	})
	exp.Record(TraceEvent{
		Timestamp:  now.Add(20 * time.Millisecond),
		RunID:      "run-42",
		Step:       1,
		Type:       "tool_completed",
		Tool:       "read_file",
		DurationMs: 12,
		Status:     "ok",
	})
	exp.Record(TraceEvent{
		Timestamp:  now.Add(40 * time.Millisecond),
		RunID:      "run-42",
		Type:       "run_finished",
		Model:      "gpt-test",
		DurationMs: 40,
		Status:     "ok",
		StopReason: "completed",
	})

	if err := exp.Flush(context.Background()); err != nil {
		t.Fatalf("Flush failed: %v", err)
	}
	if err := exp.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotHeader != "Bearer test-otel-token" {
		t.Fatalf("got Authorization header %q", gotHeader)
	}
	if len(payloads) == 0 {
		t.Fatal("expected at least one OTLP payload")
	}

	var allSpans []otlpSpan
	for _, p := range payloads {
		if len(p.ResourceSpans) != 1 || p.ResourceSpans[0].Resource.Attributes[0].Value.StringValue != "flintway-test" {
			t.Fatalf("unexpected resourceSpans: %+v", p.ResourceSpans)
		}
		allSpans = append(allSpans, p.ResourceSpans[0].ScopeSpans[0].Spans...)
	}
	if len(allSpans) != 3 {
		t.Fatalf("expected 3 spans, got %d", len(allSpans))
	}

	traceID := allSpans[0].TraceID
	if len(traceID) != 32 {
		t.Fatalf("invalid W3C traceId length: %q", traceID)
	}

	var rootSpan, reasonSpan *otlpSpan
	for i := range allSpans {
		if allSpans[i].TraceID != traceID {
			t.Fatalf("span traceId mismatch: %s vs %s", allSpans[i].TraceID, traceID)
		}
		if allSpans[i].Name == "flintway.run" {
			rootSpan = &allSpans[i]
		}
		if allSpans[i].Name == "gen_ai.reasoning" {
			reasonSpan = &allSpans[i]
		}
	}
	if rootSpan == nil || rootSpan.ParentSpanID != "" {
		t.Fatalf("expected root flintway.run span with empty parentSpanId, got %+v", rootSpan)
	}
	if reasonSpan == nil || reasonSpan.ParentSpanID != rootSpan.SpanID {
		t.Fatalf("expected gen_ai.reasoning child of root %s, got %+v", rootSpan.SpanID, reasonSpan)
	}

	foundMasked := false
	for _, attr := range reasonSpan.Attributes {
		if attr.Key == "flintway.reasoning" {
			if strings.Contains(attr.Value.StringValue, "sk-supersecretkey") {
				t.Fatalf("secret leaked in OTLP reasoning attribute: %s", attr.Value.StringValue)
			}
			if strings.Contains(attr.Value.StringValue, "***MASKED***") {
				foundMasked = true
			}
		}
	}
	if !foundMasked {
		t.Fatalf("expected masked reasoning attribute on gen_ai.reasoning span")
	}

	stats := exp.Stats()
	if stats.ExportedSpans != 3 || stats.FailedBatches != 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestOTLPConfigFromEnv(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-api-key=abc123,x-org=flintway")
	t.Setenv("OTEL_SERVICE_NAME", "custom-svc")
	t.Setenv("OTLP_INCLUDE_REASONING", "0")

	cfg, ok := OTLPConfigFromEnv()
	if !ok {
		t.Fatal("expected OTLPConfigFromEnv to return ok=true")
	}
	if cfg.Endpoint != "http://127.0.0.1:4318/v1/traces" {
		t.Fatalf("unexpected normalized endpoint: %q", cfg.Endpoint)
	}
	if cfg.ServiceName != "custom-svc" {
		t.Fatalf("unexpected service name: %q", cfg.ServiceName)
	}
	if cfg.IncludeReasoning {
		t.Fatal("expected IncludeReasoning=false when OTLP_INCLUDE_REASONING=0")
	}
	if cfg.Headers["x-api-key"] != "abc123" || cfg.Headers["x-org"] != "flintway" {
		t.Fatalf("unexpected parsed headers: %+v", cfg.Headers)
	}
}
