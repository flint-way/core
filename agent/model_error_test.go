package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// 模型失败不得被吞：RunStream 必须返回带分类的 *ModelError，
// 覆盖连接失败 / 429 / 401 / 空响应四条主路径。

func newModelErrorAgent(t *testing.T, baseURL string) *Agent {
	t.Helper()
	a := newTestAgent(t)
	a.BaseUrl = baseURL
	a.ApiKey = "test-key"
	a.Model = "test-model"
	return a
}

func assertModelError(t *testing.T, err error, wantCat ModelErrorCategory, wantStatus int) *ModelError {
	t.Helper()
	if err == nil {
		t.Fatalf("expected classified error (%s), got nil (swallowed)", wantCat)
	}
	var me *ModelError
	if !errors.As(err, &me) {
		t.Fatalf("expected *ModelError, got %T: %v", err, err)
	}
	if me.Category != wantCat {
		t.Fatalf("category = %s, want %s (err=%v)", me.Category, wantCat, err)
	}
	if me.StatusCode != wantStatus {
		t.Fatalf("status = %d, want %d (err=%v)", me.StatusCode, wantStatus, err)
	}
	if me.Title() == "" || me.Suggestion() == "" {
		t.Fatalf("title/suggestion must be non-empty: %+v", me)
	}
	return me
}

func TestRunStreamConnectionFailureClassified(t *testing.T) {
	// 起一个服务再关掉，拿到确定不可达的地址（connection refused）。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()

	a := newModelErrorAgent(t, url)
	_, err := a.RunStream(context.Background(), "帮我创建定时提醒", func(string) {})
	me := assertModelError(t, err, ModelErrConnection, 0)
	if me.Title() != "连不上模型服务" {
		t.Fatalf("title = %q", me.Title())
	}
	if me.Detail == "" {
		t.Fatal("detail (raw error) must be preserved for folded display")
	}
}

func TestRunStreamRateLimitClassified(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"code":"rate_limit_exceeded","message":"slow down"}}`)
	}))
	defer srv.Close()

	a := newModelErrorAgent(t, srv.URL)
	_, err := a.RunStream(context.Background(), "继续", func(string) {})
	me := assertModelError(t, err, ModelErrRateLimit, 429)
	if !strings.Contains(me.Title(), "429") {
		t.Fatalf("title should carry 429: %q", me.Title())
	}
	if hits.Load() < 2 {
		t.Fatalf("429 should be retried before surfacing, hits=%d", hits.Load())
	}
}

func TestRunStreamAuthFailureClassified(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":{"code":"invalid_api_key","message":"bad key"}}`)
	}))
	defer srv.Close()

	a := newModelErrorAgent(t, srv.URL)
	_, err := a.RunStream(context.Background(), "继续", func(string) {})
	me := assertModelError(t, err, ModelErrAuth, 401)
	if !strings.Contains(me.Title(), "401") || !strings.Contains(me.Suggestion(), "API Key") {
		t.Fatalf("title/suggestion = %q / %q", me.Title(), me.Suggestion())
	}
}

func TestRunStreamEmptyResponseNotSilent(t *testing.T) {
	// 网关流正常结束但零内容：旧行为是 nil err + 空白回合。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	a := newModelErrorAgent(t, srv.URL)
	out, err := a.RunStream(context.Background(), "帮我创建定时提醒", func(string) {})
	assertModelError(t, err, ModelErrEmptyResponse, 0)
	if strings.TrimSpace(out) != "" {
		t.Fatalf("out = %q, want empty", out)
	}
}

func TestRunStreamPartialThenEmptyStepClassified(t *testing.T) {
	// 截图场景：先流出「我来创建…」并调工具，工具后模型空转。
	// partial 必须保留，错误必须显式，不能 done 空白收尾。
	llm := &scriptedLLM{rounds: []string{
		"data: {\"choices\":[{\"delta\":{\"content\":\"我来创建定时提醒任务\"}}]}\n\n" +
			toolRound(ToolCall{ID: "c1", Function: Function{Name: "stub_tool", Arguments: "{}"}}),
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
	}}
	a := newScriptedAgent(t, llm, &stubTool{name: "stub_tool"})
	a.Model = "test-model"
	var streamed strings.Builder
	out, err := a.RunStream(context.Background(), "创建提醒", func(c string) { streamed.WriteString(c) })
	assertModelError(t, err, ModelErrEmptyResponse, 0)
	if !strings.Contains(streamed.String(), "我来创建定时提醒任务") {
		t.Fatalf("partial content lost: streamed=%q out=%q", streamed.String(), out)
	}
}

func TestClassifyModelErrorCategories(t *testing.T) {
	cases := []struct {
		status int
		cat    ModelErrorCategory
	}{
		{400, ModelErrBadRequest}, {401, ModelErrAuth}, {402, ModelErrQuota},
		{403, ModelErrForbidden}, {404, ModelErrNotFound}, {429, ModelErrRateLimit},
		{500, ModelErrServer}, {503, ModelErrServer},
	}
	for _, c := range cases {
		me := ClassifyModelError(&apiError{StatusCode: c.status, Msg: "m", RawMsg: "raw"})
		if me.Category != c.cat || me.Detail != "raw" {
			t.Fatalf("status %d -> %+v, want %s", c.status, me, c.cat)
		}
	}
	if ClassifyModelError(nil) != nil {
		t.Fatal("nil must stay nil")
	}
	me := ClassifyModelError(fmt.Errorf("重试 2 次后仍失败: %w",
		&ModelError{Category: ModelErrRateLimit, StatusCode: 429, Message: "限流"}))
	if me.Category != ModelErrRateLimit {
		t.Fatalf("wrapped category lost: %+v", me)
	}
}
