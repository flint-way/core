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
// 用来把 Run 卡在“模型思考中”这一步。
//
// 注意：handler 必须先把请求体读干净。net/http 只有在 body 读完（或显式
// Close）之后才会启动后台读、进而在客户端断开时取消 r.Context()；
// 否则 r.Context().Done() 永远不触发，srv.Close() 会卡死。
func blockingLLM(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
		<-r.Context().Done()
	}))
}

// waitForRunStarted 阻塞到 Run 已经持有 runMu 并进入 runLoop。
// 判据：Messages 长度已经比 base 多 n（base = 调用前先拍好的快照）。
func waitForRunStarted(t *testing.T, a *Agent, base, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(a.Messages)-base >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("Run 没有在 3s 内开始（Messages 只多了 %d，期望 %d）", len(a.Messages)-base, n)
}

// snapshotLen 读取 Messages 长度。只在 Run 尚未开始（或已结束）、
// 没有其他 goroutine 在写 Messages 的时候调用。
func snapshotLen(a *Agent) int {
	return len(a.Messages)
}

// TestRunSerializesConcurrentCalls 同一 Agent 上的两次 Run 必须串行：
// 第一次还卡在模型请求上时，第二次不能把它的用户消息写进 Messages。
func TestRunSerializesConcurrentCalls(t *testing.T) {
	srv := blockingLLM(t)
	defer srv.Close()

	a := newTestAgent(t)
	a.BaseUrl = srv.URL
	a.MaxHistory = 100     // 避免触发摘要修剪
	base := snapshotLen(a) // system 消息

	firstDone := make(chan error, 1)
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	go func() {
		_, err := a.Run(ctx1, "first")
		firstDone <- err
	}()
	waitForRunStarted(t, a, base, 1)

	// 第二次的 ctx 也必须可取消：mock 服务会一直挂到 Close，
	// 用 Background 的话测试结束时这个 Run 还握着 runMu，srv.Close() 就会卡死。
	secondDone := make(chan error, 1)
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	go func() {
		_, err := a.Run(ctx2, "second")
		secondDone <- err
	}()
	// 第二次 Run 应当阻塞在 runMu 上，一条消息都写不进去。
	time.Sleep(150 * time.Millisecond)
	if n := snapshotLen(a) - base; n != 1 {
		t.Fatalf("Messages 应只多 1 条，实际多了 %d（第二次 Run 没被串行化）", n)
	}
	select {
	case err := <-secondDone:
		t.Fatalf("第二次 Run 不该在第一次结束前返回，却返回了 %v", err)
	default:
	}

	// 放行：取消第一次，第二次随即拿到锁并开始。
	cancel1()
	select {
	case err := <-firstDone:
		if err == nil {
			t.Fatal("被取消的 Run 应返回错误")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("第一次 Run 取消后 3s 内没返回")
	}
	waitForRunStarted(t, a, base, 2)
}

// TestSwitchSessionBlocksWhileRunInflight Run 在途时切换会话必须排队，
// 不能把正在使用的 Messages 换掉。
func TestSwitchSessionBlocksWhileRunInflight(t *testing.T) {
	srv := blockingLLM(t)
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
	base := snapshotLen(a) // NewSession 后只有 system 消息

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		_, err := a.Run(ctx, "hi")
		runDone <- err
	}()
	waitForRunStarted(t, a, base, 1)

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
	srv := blockingLLM(t)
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
