package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func newTodoTestAgent(t *testing.T) *Agent {
	t.Helper()
	ag := NewAgent()
	// 隔离：NewAgent 会读环境变量/内存存储，这里只关心 todo 逻辑
	ag.EnableMemory = false
	ag.MemoryStore = nil
	ag.CurrentSession = nil
	ag.Messages = []Message{{Role: "system", Message: "sys"}}
	return ag
}

func TestTodoWriteAndRead(t *testing.T) {
	ag := newTodoTestAgent(t)
	tool := NewTodoWriteTool(ag)

	out, err := tool.Execute(context.Background(), `{"action":"write","todos":[
		{"content":"读 a.go","status":"completed"},
		{"content":"改 b.go","status":"in_progress"},
		{"content":"跑测试","status":"pending"},
		{"content":"   "},
		{"content":"非法状态","status":"weird"}
	]}`)
	if err != nil {
		t.Fatalf("write failed: %v", err)
	}
	if !strings.Contains(out, "共 4 项") {
		t.Fatalf("expected 4 items, got: %s", out)
	}
	items := ag.GetTodo()
	if len(items) != 4 {
		t.Fatalf("expected 4 stored items, got %d", len(items))
	}
	if items[3].Status != "pending" {
		t.Fatalf("invalid status should normalize to pending, got %q", items[3].Status)
	}

	out, err = tool.Execute(context.Background(), `{"action":"read"}`)
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	for _, want := range []string{"共 4 项", "[completed] 读 a.go", "[in_progress] 改 b.go", "[pending] 跑测试"} {
		if !strings.Contains(out, want) {
			t.Errorf("read output missing %q: %s", want, out)
		}
	}
}

func TestTodoWriteInvalidAction(t *testing.T) {
	ag := newTodoTestAgent(t)
	tool := NewTodoWriteTool(ag)
	if _, err := tool.Execute(context.Background(), `{"action":"delete"}`); err == nil {
		t.Fatal("expected error for invalid action")
	}
	if _, err := tool.Execute(context.Background(), `not-json`); err == nil {
		t.Fatal("expected error for invalid json")
	}
}

func TestTodoWriteCapAndEmptyList(t *testing.T) {
	ag := newTodoTestAgent(t)
	tool := NewTodoWriteTool(ag)

	var sb strings.Builder
	sb.WriteString(`{"action":"write","todos":[`)
	for i := 0; i < maxTodoItems+10; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString(`{"content":"x"}`)
	}
	sb.WriteString(`]}`)
	if _, err := tool.Execute(context.Background(), sb.String()); err != nil {
		t.Fatalf("write cap failed: %v", err)
	}
	if n := len(ag.GetTodo()); n != maxTodoItems {
		t.Fatalf("expected cap at %d, got %d", maxTodoItems, n)
	}

	if _, err := tool.Execute(context.Background(), `{"action":"write","todos":[]}`); err != nil {
		t.Fatalf("write empty failed: %v", err)
	}
	if n := len(ag.GetTodo()); n != 0 {
		t.Fatalf("expected empty list, got %d", n)
	}
	out, _ := tool.Execute(context.Background(), `{"action":"read"}`)
	if !strings.Contains(out, "为空") {
		t.Fatalf("expected empty message, got: %s", out)
	}
}

func TestTodoReminderInjection(t *testing.T) {
	ag := newTodoTestAgent(t)
	tool := NewTodoWriteTool(ag)

	// 无清单时不应注入
	ag.InjectTodoReminder()
	if len(ag.Messages) != 1 {
		t.Fatalf("expected no injection when empty, got %d messages", len(ag.Messages))
	}

	_, err := tool.Execute(context.Background(), `{"action":"write","todos":[{"content":"任务A","status":"in_progress"}]}`)
	if err != nil {
		t.Fatalf("write failed: %v", err)
	}
	ag.InjectTodoReminder()
	if len(ag.Messages) != 2 || !strings.Contains(ag.Messages[1].Message, "【当前任务待办清单】") {
		t.Fatalf("expected todo reminder injected, got %+v", ag.Messages)
	}
	if !strings.Contains(ag.Messages[1].Message, "[进行中] 任务A") {
		t.Fatalf("reminder content wrong: %q", ag.Messages[1].Message)
	}

	// 用户发送新消息后再次注入：应在尾部区间原地 upsert 而不是重复追加
	ag.Messages = append(ag.Messages, Message{Role: "user", Message: "继续"})
	ag.InjectTodoReminder()
	cnt := 0
	idx := -1
	for i, m := range ag.Messages {
		if strings.Contains(m.Message, "【当前任务待办清单】") {
			cnt++
			idx = i
		}
	}
	if cnt != 1 {
		t.Fatalf("expected exactly 1 todo reminder after upsert, got %d: %+v", cnt, ag.Messages)
	}
	if idx < 0 || ag.Messages[idx].Role != "system" || !strings.Contains(ag.Messages[idx].Message, "任务A") {
		t.Fatalf("todo reminder should be upserted in tail zone, got %+v", ag.Messages)
	}
	if len(ag.Messages) != 3 {
		t.Fatalf("upsert must not grow history, got %d", len(ag.Messages))
	}

	// 清单清空后提醒应被移除
	_, _ = tool.Execute(context.Background(), `{"action":"write","todos":[]}`)
	ag.InjectTodoReminder()
	for _, m := range ag.Messages {
		if strings.Contains(m.Message, "【当前任务待办清单】") {
			t.Fatalf("reminder should be removed when list emptied: %+v", ag.Messages)
		}
	}
	if len(ag.Messages) != 2 {
		t.Fatalf("expected reminder removed (sys + user), got %d: %+v", len(ag.Messages), ag.Messages)
	}
}

func TestTodoEventEmitted(t *testing.T) {
	ag := newTodoTestAgent(t)
	got := make(chan []TodoItem, 1)
	ag.Events.Subscribe(func(e Event) {
		if e.Type == EventTodo {
			select {
			case got <- e.Data.([]TodoItem):
			default:
			}
		}
	})
	tool := NewTodoWriteTool(ag)
	_, err := tool.Execute(context.Background(), `{"action":"write","todos":[{"content":"X"}]}`)
	if err != nil {
		t.Fatalf("write failed: %v", err)
	}
	select {
	case items := <-got:
		if len(items) != 1 || items[0].Content != "X" {
			t.Fatalf("unexpected event payload: %+v", items)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected EventTodo")
	}
}

// 保证 JSON 往返结构稳定（事件负载/UI 序列化依赖）
func TestTodoItemJSONRoundTrip(t *testing.T) {
	in := []TodoItem{{Content: "a", Status: "completed"}}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `[{"content":"a","status":"completed"}]` {
		t.Fatalf("unexpected json: %s", b)
	}
	var out []TodoItem
	if err := json.Unmarshal(b, &out); err != nil || len(out) != 1 || out[0].Status != "completed" {
		t.Fatalf("round trip failed: %v %+v", err, out)
	}
}
