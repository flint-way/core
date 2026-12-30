package scheduler

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// 同任务并发触发防重：RunNow 与 RunNow/Tick 并发时只跑一次。
func TestSchedulerSameJobNoDoubleRun(t *testing.T) {
	var runs atomic.Int64
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	s := New(func(ctx context.Context, job JobSpec) (string, error) {
		runs.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return "ok", nil
	})
	if err := s.Add(JobSpec{ID: "j1", Schedule: "@every 1h", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			_, err := s.RunNow(context.Background(), "j1")
			errCh <- err
		}()
	}
	<-started
	// 防重拒绝应立即返回（不等在途执行结束）。
	var firstErr error
	select {
	case firstErr = <-errCh:
	case <-time.After(2 * time.Second):
		t.Fatal("并发 RunNow 未被防重拒绝（疑似双跑或阻塞等待）")
	}
	if !errors.Is(firstErr, ErrJobAlreadyRunning) {
		t.Fatalf("并发 RunNow 应返回 ErrJobAlreadyRunning，got %v", firstErr)
	}
	// 在途期间 Tick 也不得双跑（到期也不行）。
	s.mu.Lock()
	s.jobs["j1"].spec.NextRunAt = time.Now().Add(-time.Minute)
	s.mu.Unlock()
	s.Tick(context.Background())
	if runs.Load() != 1 {
		t.Fatalf("同任务双跑了：runs=%d", runs.Load())
	}
	if !s.IsRunning("j1") {
		t.Fatal("IsRunning 应为 true")
	}
	close(release)
	if err := <-errCh; err != nil {
		t.Fatalf("在途执行应成功，got %v", err)
	}
	// 结束后可再次运行。
	if _, err := s.RunNow(context.Background(), "j1"); err != nil {
		t.Fatalf("结束后重跑失败: %v", err)
	}
}

// Stop 有界等待：runner 忽略 ctx 挂死时 StopTimeout 按时返回 false。
func TestSchedulerStopBounded(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	s := New(func(ctx context.Context, job JobSpec) (string, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release // 忽略 ctx 取消
		return "ok", nil
	})
	now := time.Now()
	s.SetClock(func() time.Time { return now })
	if err := s.Add(JobSpec{ID: "j1", Schedule: "@every 1h", Enabled: true, NextRunAt: now.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	s.Start(context.Background(), 10*time.Millisecond)
	<-started
	start := time.Now()
	if s.StopTimeout(200 * time.Millisecond) {
		t.Fatal("runner 挂死时 StopTimeout 应返回 false")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("StopTimeout 超时未有界返回: %v", elapsed)
	}
	close(release)
	// 循环退出后再次 Stop 立即返回 true（无循环在跑）。
	deadline := time.Now().Add(2 * time.Second)
	for s.IsRunning("j1") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !s.StopTimeout(time.Second) {
		t.Fatal("无循环时 StopTimeout 应返回 true")
	}
}
