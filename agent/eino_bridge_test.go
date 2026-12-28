package agent

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"

	"github.com/flint-way/core/provider"
	"github.com/flint-way/core/types"
)

type fakeProvider struct{ lastReq *provider.Request }

func (f *fakeProvider) Name() string { return "openai" }
func (f *fakeProvider) Complete(_ context.Context, req *provider.Request) (*provider.Response, error) {
	f.lastReq = req
	return &provider.Response{
		Message: types.Message{Role: "assistant", Message: "hi", ReasoningSig: "sig-1"},
		Usage:   provider.Usage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5},
	}, nil
}
func (f *fakeProvider) Stream(_ context.Context, req *provider.Request) (provider.Stream, error) {
	f.lastReq = req
	return &fakeStream{events: []*provider.StreamEvent{
		{Type: provider.EventTextDelta, Text: "he"},
		{Type: provider.EventTextDelta, Text: "llo"},
		{Type: provider.EventDone},
	}}, nil
}
func (f *fakeProvider) Embed(_ context.Context, _ *provider.EmbedRequest) (*provider.EmbedResponse, error) {
	return &provider.EmbedResponse{}, nil
}

type fakeStream struct {
	events []*provider.StreamEvent
	i      int
}

func (s *fakeStream) Next() (*provider.StreamEvent, error) {
	if s.i >= len(s.events) {
		return nil, io.EOF
	}
	ev := s.events[s.i]
	s.i++
	return ev, nil
}
func (s *fakeStream) Close() error { return nil }

func TestEinoChatModelAdapter(t *testing.T) {
	// provider.Stream 结束约定为 io.EOF；fakeStream 用自定义错误时适配层应透传，
	// 这里改用真实 EOF 语义验证 Generate 路径与签名往返。
	ag, err := New(WithModel("gpt-test"))
	if err != nil {
		t.Fatal(err)
	}
	fp := &fakeProvider{}
	ag.providers.Register(fp)

	m := ag.EinoChatModel()
	out, err := m.Generate(context.Background(), []*schema.Message{
		schema.SystemMessage("sys"),
		schema.UserMessage("hello"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Content != "hi" || out.ResponseMeta.Usage.TotalTokens != 5 {
		t.Fatalf("unexpected output: %+v", out)
	}
	if fp.lastReq == nil || len(fp.lastReq.SystemBlocks) != 1 || fp.lastReq.SystemBlocks[0].Text != "sys" {
		t.Fatalf("system block not forwarded: %+v", fp.lastReq)
	}
	if got := schemaToCoreMessage(out).ReasoningSig; got != "sig-1" {
		t.Fatalf("reasoning sig roundtrip = %q", got)
	}
}

func TestEinoTurnLoopPushAndPreempt(t *testing.T) {
	ag, err := New(WithModel("gpt-test"))
	if err != nil {
		t.Fatal(err)
	}
	ag.providers.Register(&fakeProvider{})
	done := make(chan string, 4)
	loop := ag.NewEinoTurnLoop(func(s string) { done <- s })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go loop.Run(ctx)
	defer loop.Stop()

	if !loop.Push("first") {
		t.Fatal("push rejected")
	}
	select {
	case got := <-done:
		if !strings.Contains(got, "hello") {
			t.Fatalf("unexpected turn output %q", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("turn loop did not produce output")
	}
	if !loop.Preempt("second") {
		t.Fatal("preempt rejected")
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("preempt turn did not produce output")
	}
}
