package events

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 慢订阅者不得阻塞 Publish（loop）：首个事件最多等 publishGrace，
// 滞后后零等待；快订阅者仍同步收到全部事件。
func TestPublishSlowSubscriberDoesNotBlock(t *testing.T) {
	bus := NewEventBus()
	release := make(chan struct{})
	var slowGot atomic.Int64
	unsubSlow := bus.Subscribe(func(Event) {
		<-release // 卡死直到测试放行
		slowGot.Add(1)
	})
	defer unsubSlow()
	var fastGot atomic.Int64
	unsubFast := bus.Subscribe(func(Event) { fastGot.Add(1) })
	defer unsubFast()

	start := time.Now()
	for i := 0; i < 20; i++ {
		bus.Publish(Event{Type: EventTool})
	}
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("Publish 被慢订阅者阻塞 %v", elapsed)
	}
	if fastGot.Load() != 20 {
		t.Fatalf("快订阅者应同步收到 20 个事件，got %d", fastGot.Load())
	}
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for slowGot.Load() < 20 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if slowGot.Load() != 20 {
		t.Fatalf("慢订阅者放行后应补齐排队事件，got %d", slowGot.Load())
	}
}

// 队列满丢弃+计数，不阻塞、不无限增长。
func TestPublishDropsWhenSubscriberQueueFull(t *testing.T) {
	bus := NewEventBus()
	release := make(chan struct{})
	unsub := bus.Subscribe(func(Event) { <-release })
	defer unsub()
	start := time.Now()
	for i := 0; i < subscriberQueueSize+50; i++ {
		bus.Publish(Event{Type: EventReasoning})
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("队列满时 Publish 仍被阻塞")
	}
	if bus.DroppedEvents() == 0 {
		t.Fatal("队列满应丢弃并计数")
	}
	close(release)
}

// 取消订阅后排队事件不再投递。
func TestUnsubscribeDropsQueued(t *testing.T) {
	bus := NewEventBus()
	release := make(chan struct{})
	var got atomic.Int64
	unsub := bus.Subscribe(func(Event) {
		<-release
		got.Add(1)
	})
	bus.Publish(Event{Type: EventTool}) // 卡在回调里
	bus.Publish(Event{Type: EventTool}) // 排队
	unsub()
	close(release)
	time.Sleep(100 * time.Millisecond)
	if got.Load() > 1 {
		t.Fatalf("取消后排队事件不应投递，got %d", got.Load())
	}
	bus.Publish(Event{Type: EventTool})
	time.Sleep(50 * time.Millisecond)
	if got.Load() > 1 {
		t.Fatalf("取消后新事件不应投递，got %d", got.Load())
	}
}

// 并发 Publish/Subscribe/Unsubscribe 无竞态（-race 覆盖）。
func TestBusConcurrent(t *testing.T) {
	bus := NewEventBus()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				unsub := bus.Subscribe(func(Event) {})
				bus.Publish(Event{Type: EventSteps})
				unsub()
			}
		}()
	}
	wg.Wait()
	if bus.SubscriberCount() != 0 {
		t.Fatalf("订阅者应全部取消，got %d", bus.SubscriberCount())
	}
}

// 回调内重入 Publish 不得自死锁到宽限超时（tool 回调入队触发
// queue 事件的真实模式），且重入事件随后有序投递。
func TestPublishReentrantFromCallback(t *testing.T) {
	bus := NewEventBus()
	var mu sync.Mutex
	var order []EventType
	done := make(chan struct{})
	unsub := bus.Subscribe(func(ev Event) {
		mu.Lock()
		order = append(order, ev.Type)
		mu.Unlock()
		if ev.Type == EventTool {
			bus.Publish(Event{Type: EventQueue})
		}
		if ev.Type == EventQueue {
			close(done)
		}
	})
	defer unsub()
	start := time.Now()
	bus.Publish(Event{Type: EventTool})
	if elapsed := time.Since(start); elapsed > publishGrace {
		t.Fatalf("重入 Publish 疑似自死锁等待: %v", elapsed)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("重入事件未投递")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(order) != 2 || order[0] != EventTool || order[1] != EventQueue {
		t.Fatalf("投递顺序错误: %v", order)
	}
}
