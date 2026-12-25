package observability

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const MaxReasoningTraceBytes = 4096

// OTLPConfig 配置零依赖 OpenTelemetry OTLP/HTTP JSON 导出器。
type OTLPConfig struct {
	Endpoint         string
	Headers          map[string]string
	ServiceName      string
	IncludeReasoning bool
	BatchSize        int
	FlushInterval    time.Duration
	Timeout          time.Duration
	Client           *http.Client
}

// DefaultOTLPConfig 返回推荐的 OTLP 默认配置（开启推理轨迹导出）。
func DefaultOTLPConfig(endpoint string) OTLPConfig {
	return OTLPConfig{
		Endpoint:         normalizeOTLPEndpoint(endpoint),
		ServiceName:      "flintway-core",
		IncludeReasoning: true,
		BatchSize:        32,
		FlushInterval:    2 * time.Second,
		Timeout:          5 * time.Second,
	}
}

// OTLPConfigFromEnv 从标准 OTEL_* 环境变量解析 OTLP 配置；未配置端点时返回 false。
func OTLPConfigFromEnv() (OTLPConfig, bool) {
	ep := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"))
	if ep == "" {
		ep = strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	}
	if ep == "" {
		return OTLPConfig{}, false
	}
	cfg := DefaultOTLPConfig(ep)
	if svc := strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME")); svc != "" {
		cfg.ServiceName = svc
	}
	if rawHeaders := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_HEADERS")); rawHeaders != "" {
		cfg.Headers = parseOTLPHeaders(rawHeaders)
	}
	if rawReason := strings.ToLower(strings.TrimSpace(os.Getenv("OTLP_INCLUDE_REASONING"))); rawReason == "0" || rawReason == "false" {
		cfg.IncludeReasoning = false
	}
	return cfg, true
}

func normalizeOTLPEndpoint(ep string) string {
	ep = strings.TrimRight(strings.TrimSpace(ep), "/")
	if ep == "" {
		return ""
	}
	if strings.HasSuffix(strings.ToLower(ep), "/v1/traces") {
		return ep
	}
	return ep + "/v1/traces"
}

func parseOTLPHeaders(raw string) map[string]string {
	out := make(map[string]string)
	for _, pair := range strings.Split(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		k, v, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k != "" {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// OTLPStats 记录 OTLP 导出器的累计发送与丢弃统计。
type OTLPStats struct {
	ExportedSpans int64 `json:"exported_spans"`
	DroppedSpans  int64 `json:"dropped_spans"`
	FailedBatches int64 `json:"failed_batches"`
}

// OTLPExporter 异步批量将 TraceEvent 转换为 W3C OTLP/HTTP JSON Span 并上报。
type OTLPExporter struct {
	cfg      OTLPConfig
	client   *http.Client
	ch       chan TraceEvent
	flushCh  chan chan error
	stopCh   chan struct{}
	doneCh   chan struct{}
	closeOnce sync.Once
	closed   atomic.Bool

	seq      atomic.Uint64
	exported atomic.Int64
	dropped  atomic.Int64
	failed   atomic.Int64
}

// NewOTLPExporter 创建并启动后台 OTLP 导出器。
func NewOTLPExporter(cfg OTLPConfig) (*OTLPExporter, error) {
	cfg.Endpoint = normalizeOTLPEndpoint(cfg.Endpoint)
	if cfg.Endpoint == "" {
		return nil, fmt.Errorf("OTLP endpoint 不能为空")
	}
	if strings.TrimSpace(cfg.ServiceName) == "" {
		cfg.ServiceName = "flintway-core"
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 32
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = 2 * time.Second
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 5 * time.Second
	}
	client := cfg.Client
	if client == nil {
		client = &http.Client{Timeout: cfg.Timeout}
	}
	capSize := cfg.BatchSize * 4
	if capSize < 128 {
		capSize = 128
	}

	e := &OTLPExporter{
		cfg:     cfg,
		client:  client,
		ch:      make(chan TraceEvent, capSize),
		flushCh: make(chan chan error, 8),
		stopCh:  make(chan struct{}),
		doneCh:  make(chan struct{}),
	}
	go e.worker()
	return e, nil
}

// Record 非阻塞入队一条 TraceEvent；队列满时静默计数丢弃，绝不阻塞 Agent 主循环。
func (e *OTLPExporter) Record(ev TraceEvent) {
	if e == nil || e.closed.Load() {
		return
	}
	if ev.Type == "reasoning" && !e.cfg.IncludeReasoning {
		return
	}
	select {
	case e.ch <- ev:
	default:
		e.dropped.Add(1)
	}
}

// Stats 返回当前导出统计快照。
func (e *OTLPExporter) Stats() OTLPStats {
	if e == nil {
		return OTLPStats{}
	}
	return OTLPStats{
		ExportedSpans: e.exported.Load(),
		DroppedSpans:  e.dropped.Load(),
		FailedBatches: e.failed.Load(),
	}
}

// Flush 同步等待当前缓冲队列中的所有 Span 完成发送。
func (e *OTLPExporter) Flush(ctx context.Context) error {
	if e == nil || e.closed.Load() {
		return nil
	}
	ack := make(chan error, 1)
	select {
	case e.flushCh <- ack:
	case <-e.doneCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-ack:
		return err
	case <-e.doneCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close 刷出剩余缓冲并幂等关闭后台协程。
func (e *OTLPExporter) Close() error {
	if e == nil {
		return nil
	}
	e.closeOnce.Do(func() {
		e.closed.Store(true)
		close(e.stopCh)
		<-e.doneCh
	})
	return nil
}

func (e *OTLPExporter) worker() {
	defer close(e.doneCh)
	ticker := time.NewTicker(e.cfg.FlushInterval)
	defer ticker.Stop()

	batch := make([]TraceEvent, 0, e.cfg.BatchSize)
	flushBatch := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := e.sendBatch(batch)
		batch = batch[:0]
		return err
	}

	drainAll := func() error {
		for {
			select {
			case ev := <-e.ch:
				batch = append(batch, ev)
				if len(batch) >= e.cfg.BatchSize {
					if err := flushBatch(); err != nil {
						return err
					}
				}
			default:
				return flushBatch()
			}
		}
	}

	for {
		select {
		case ev := <-e.ch:
			batch = append(batch, ev)
			if len(batch) >= e.cfg.BatchSize {
				_ = flushBatch()
			}
		case <-ticker.C:
			_ = flushBatch()
		case ack := <-e.flushCh:
			ack <- drainAll()
		case <-e.stopCh:
			_ = drainAll()
			return
		}
	}
}

type otlpExportTraceRequest struct {
	ResourceSpans []otlpResourceSpans `json:"resourceSpans"`
}

type otlpResourceSpans struct {
	Resource   otlpResource     `json:"resource"`
	ScopeSpans []otlpScopeSpans `json:"scopeSpans"`
}

type otlpResource struct {
	Attributes []otlpKeyValue `json:"attributes"`
}

type otlpScopeSpans struct {
	Scope otlpInstrumentationScope `json:"scope"`
	Spans []otlpSpan               `json:"spans"`
}

type otlpInstrumentationScope struct {
	Name string `json:"name"`
}

type otlpSpan struct {
	TraceID           string         `json:"traceId"`
	SpanID            string         `json:"spanId"`
	ParentSpanID      string         `json:"parentSpanId,omitempty"`
	Name              string         `json:"name"`
	Kind              int            `json:"kind"`
	StartTimeUnixNano string         `json:"startTimeUnixNano"`
	EndTimeUnixNano   string         `json:"endTimeUnixNano"`
	Attributes        []otlpKeyValue `json:"attributes,omitempty"`
	Status            otlpStatus     `json:"status"`
}

type otlpKeyValue struct {
	Key   string       `json:"key"`
	Value otlpAnyValue `json:"value"`
}

type otlpAnyValue struct {
	StringValue string `json:"stringValue,omitempty"`
	IntValue    string `json:"intValue,omitempty"`
}

type otlpStatus struct {
	Code    int    `json:"code"`
	Message string `json:"message,omitempty"`
}

func otlpStrAttr(k, v string) otlpKeyValue {
	return otlpKeyValue{Key: k, Value: otlpAnyValue{StringValue: v}}
}

func otlpIntAttr(k string, v int64) otlpKeyValue {
	return otlpKeyValue{Key: k, Value: otlpAnyValue{IntValue: strconv.FormatInt(v, 10)}}
}

func deterministicHexID(seed string, nBytes int) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:nBytes])
}

func (e *OTLPExporter) traceEventToOTLPSpan(ev TraceEvent) otlpSpan {
	runKey := strings.TrimSpace(ev.RunID)
	if runKey == "" {
		runKey = "general"
	}
	traceID := deterministicHexID("trace:"+runKey, 16)
	rootSpanID := deterministicHexID("root:"+runKey, 8)

	endTime := ev.Timestamp
	if endTime.IsZero() {
		endTime = time.Now()
	}
	startTime := endTime
	if ev.DurationMs > 0 {
		startTime = endTime.Add(-time.Duration(ev.DurationMs) * time.Millisecond)
	}

	var spanID, parentSpanID, name string
	switch ev.Type {
	case "run_finished":
		spanID = rootSpanID
		parentSpanID = ""
		name = "flintway.run"
	case "model_called":
		spanID = deterministicHexID(fmt.Sprintf("span:%s:%d", runKey, e.seq.Add(1)), 8)
		parentSpanID = rootSpanID
		name = "gen_ai.chat"
	case "reasoning":
		spanID = deterministicHexID(fmt.Sprintf("span:%s:%d", runKey, e.seq.Add(1)), 8)
		parentSpanID = rootSpanID
		name = "gen_ai.reasoning"
	case "tool_completed":
		spanID = deterministicHexID(fmt.Sprintf("span:%s:%d", runKey, e.seq.Add(1)), 8)
		parentSpanID = rootSpanID
		if ev.Tool != "" {
			name = "tool." + ev.Tool
		} else {
			name = "tool.unknown"
		}
	default:
		spanID = deterministicHexID(fmt.Sprintf("span:%s:%d", runKey, e.seq.Add(1)), 8)
		parentSpanID = rootSpanID
		name = "flintway." + ev.Type
	}

	attrs := []otlpKeyValue{
		otlpStrAttr("gen_ai.system", "openai"),
		otlpStrAttr("flintway.run_id", runKey),
		otlpStrAttr("flintway.event.type", ev.Type),
	}
	if ev.SessionID != "" {
		attrs = append(attrs, otlpStrAttr("flintway.session_id", ev.SessionID))
	}
	if ev.Step > 0 {
		attrs = append(attrs, otlpIntAttr("flintway.step", int64(ev.Step)))
	}
	if ev.Model != "" {
		attrs = append(attrs, otlpStrAttr("gen_ai.request.model", ev.Model))
	}
	if ev.Tokens > 0 {
		attrs = append(attrs, otlpIntAttr("gen_ai.usage.total_tokens", int64(ev.Tokens)))
	}
	if ev.Tool != "" {
		attrs = append(attrs, otlpStrAttr("flintway.tool.name", ev.Tool))
	}
	if ev.Status != "" {
		attrs = append(attrs, otlpStrAttr("flintway.status", ev.Status))
	}
	if ev.StopReason != "" {
		attrs = append(attrs, otlpStrAttr("flintway.stop_reason", ev.StopReason))
	}
	if ev.Detail != "" {
		if ev.Type == "reasoning" {
			attrs = append(attrs, otlpStrAttr("flintway.reasoning", SanitizeDetailLimit(ev.Detail, MaxReasoningTraceBytes)))
		} else {
			attrs = append(attrs, otlpStrAttr("flintway.detail", SanitizeDetail(ev.Detail)))
		}
	}

	status := otlpStatus{Code: 1}
	switch strings.ToLower(strings.TrimSpace(ev.Status)) {
	case "error", "denied", "panic":
		status = otlpStatus{Code: 2, Message: SanitizeDetail(ev.Detail)}
	}

	return otlpSpan{
		TraceID:           traceID,
		SpanID:            spanID,
		ParentSpanID:      parentSpanID,
		Name:              name,
		Kind:              1, // SPAN_KIND_INTERNAL
		StartTimeUnixNano: strconv.FormatInt(startTime.UnixNano(), 10),
		EndTimeUnixNano:   strconv.FormatInt(endTime.UnixNano(), 10),
		Attributes:        attrs,
		Status:            status,
	}
}

func (e *OTLPExporter) sendBatch(events []TraceEvent) error {
	spans := make([]otlpSpan, 0, len(events))
	for _, ev := range events {
		spans = append(spans, e.traceEventToOTLPSpan(ev))
	}

	payload := otlpExportTraceRequest{
		ResourceSpans: []otlpResourceSpans{
			{
				Resource: otlpResource{
					Attributes: []otlpKeyValue{
						otlpStrAttr("service.name", e.cfg.ServiceName),
					},
				},
				ScopeSpans: []otlpScopeSpans{
					{
						Scope: otlpInstrumentationScope{Name: "github.com/flint-way/core"},
						Spans: spans,
					},
				},
			},
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		e.failed.Add(1)
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), e.cfg.Timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.cfg.Endpoint, bytes.NewReader(body))
	if err != nil {
		e.failed.Add(1)
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range e.cfg.Headers {
		if k != "" {
			req.Header.Set(k, v)
		}
	}

	resp, err := e.client.Do(req)
	if err != nil {
		e.failed.Add(1)
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		e.failed.Add(1)
		return fmt.Errorf("OTLP HTTP %d", resp.StatusCode)
	}
	e.exported.Add(int64(len(spans)))
	return nil
}
