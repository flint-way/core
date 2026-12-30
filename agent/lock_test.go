package agent

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// blockingLLM 是一个一直挂起、直到请求被取消才返回的 mock LLM，
// 用来把 Run 卡在“模型思考中”这一步。每次请求到达时向 arrived
// 发一个信号：用户消息在发请求前已写入 Messages 且 Run 全程持有
// runMu，所以“请求到达”就是 Run 已开始并卡住的同步点。测试靠这个
// channel 同步，绝不无锁轮询 a.Messages——那与 Run goroutine 的
// append 是数据竞争（-race 必报），且 runMu 在 Run 期间一直被持有，
// 加锁读也读不到中途状态。
//
// 注意：handler 必须先把请求体读干净。net/http 只有在 body 读完（或显式
// Close）之后才会启动后台读、进而在客户端断开时取消 r.Context()；
// 否则 r.Context().Done() 永远不触发，srv.Close() 会卡死。
func blockingLLM(t *testing.T) (*httptest.Server, <-chan struct{}) {
	t.Helper()
	arrived := make(chan struct{}, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
		arrived <- struct{}{}
		<-r.Context().Done()
	}))
	return srv, arrived
}

// waitModelRequest 阻塞到下一次模型请求到达 mock 服务（即某个 Run
// 已持有 runMu、写完用户消息并卡在模型调用上）。
func waitModelRequest(t *testing.T, arrived <-chan struct{}) {
	t.Helper()
	select {
	case <-arrived:
	case <-time.After(3 * time.Second):
		t.Fatal("3s 内没有模型请求到达（Run 没有开始或被卡住）")
	}
}

// TestRunSerializesConcurrentCalls 同一 Agent 上的两次 Run 必须串行：
// 第一次还卡在模型请求上时，第二次不能把它的用户消息写进 Messages。
func TestRunSerializesConcurrentCalls(t *testing.T) {
	srv, arrived := blockingLLM(t)
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	a.MaxHistory = 100 // 避免触发摘要修剪

	firstDone := make(chan error, 1)
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	go func() {
		_, err := a.Run(ctx1, "first")
		firstDone <- err
	}()
	waitModelRequest(t, arrived)

	// 第二次的 ctx 也必须可取消：mock 服务会一直挂到 Close，
	// 用 Background 的话测试结束时这个 Run 还握着 runMu，srv.Close() 就会卡死。
	secondDone := make(chan error, 1)
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	go func() {
		_, err := a.Run(ctx2, "second")
		secondDone <- err
	}()
	// 第二次 Run 应当阻塞在 runMu 上：既不返回，也发不出模型请求。
	select {
	case <-arrived:
		t.Fatal("第一次 Run 未结束时第二次就发出了模型请求（没被串行化）")
	case err := <-secondDone:
		t.Fatalf("第二次 Run 不该在第一次结束前返回，却返回了 %v", err)
	case <-time.After(150 * time.Millisecond):
	}

	// 放行：取消第一次，第二次随即拿到锁并发出模型请求。
	cancel1()
	select {
	case err := <-firstDone:
		if err == nil {
			t.Fatal("被取消的 Run 应返回错误")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("第一次 Run 取消后 3s 内没返回")
	}
	waitModelRequest(t, arrived)

	cancel2()
	select {
	case err := <-secondDone:
		if err == nil {
			t.Fatal("被取消的 Run 应返回错误")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("第二次 Run 取消后 3s 内没返回")
	}

	// 两个 Run 都已结束（channel 同步），此时读 Messages 安全：
	// 两条用户消息应按 first、second 顺序各出现一次。
	var users []string
	for _, m := range a.Messages {
		if m.Role == "user" {
			users = append(users, m.Message)
		}
	}
	if len(users) != 2 || users[0] != "first" || users[1] != "second" {
		t.Fatalf("用户消息应为 [first second]，实际 %v", users)
	}
}

// TestSwitchSessionBlocksWhileRunInflight Run 在途时切换会话必须排队，
// 不能把正在使用的 Messages 换掉。
func TestSwitchSessionBlocksWhileRunInflight(t *testing.T) {
	srv, arrived := blockingLLM(t)
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	a.MaxHistory = 100
	if err := a.EnableMemorySupport(t.TempDir()); err != nil {
		t.Fatalf("EnableMemorySupport: %v", err)
	}
	first := a.CurrentSessionID()
	if err := a.NewSession("second"); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	second := a.CurrentSessionID()
	if first == second || second == "" {
		t.Fatalf("会话 ID 异常: first=%q second=%q", first, second)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		_, err := a.Run(ctx, "hi")
		runDone <- err
	}()
	waitModelRequest(t, arrived)

	switched := make(chan error, 1)
	go func() { switched <- a.SwitchSession(first) }()

	select {
	case err := <-switched:
		t.Fatalf("Run 在途时 SwitchSession 不该返回，却返回了 %v", err)
	case <-time.After(150 * time.Millisecond):
	}

	cancel()
	select {
	case err := <-runDone:
		if err == nil {
			t.Fatal("被取消的 Run 应返回错误")
		} else if !errors.Is(err, context.Canceled) {
			t.Logf("Run 返回的错误（未包装 context.Canceled，可接受）: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run 取消后 3s 内没返回")
	}

	select {
	case err := <-switched:
		if err != nil {
			t.Fatalf("Run 结束后 SwitchSession 应成功，得到 %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run 结束后 SwitchSession 3s 内还是卡着")
	}
	if got := a.CurrentSessionID(); got != first {
		t.Fatalf("切换后当前会话应为 %s，实际 %s", first, got)
	}
}

// TestLockSurvivesGoRaceDetector 不依赖时序的回归：并发从各入口调用，
// 在 -race 下不应出现数据竞争。
func TestLockSurvivesGoRaceDetector(t *testing.T) {
	srv, _ := blockingLLM(t)
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	a.MaxHistory = 100
	if err := a.EnableMemorySupport(t.TempDir()); err != nil {
		t.Fatalf("EnableMemorySupport: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			switch i % 4 {
			case 0:
				_, _ = a.Run(ctx, "x")
			case 1:
				_, _ = a.RunStream(ctx, "x", nil)
			case 2:
				_ = a.SetSystemPrompt("p")
			case 3:
				_ = a.SwitchSession(a.CurrentSessionID())
			}
		}(i)
	}
	close(start)
	// 给 goroutine 一点时间进入各自入口，然后统一取消，让 Run 退出。
	time.Sleep(100 * time.Millisecond)
	cancel()
	wg.Wait()
}
