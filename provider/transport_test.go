package provider

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func TestSSEReader(t *testing.T) {
	raw := ": heartbeat\r\n" +
		"event: message_start\r\n" +
		"data: {\"type\":\"message_start\",\r\n" +
		"data: \"x\":1}\r\n" +
		"\r\n" +
		"data:{\"type\":\"ping\"}\n" +
		"\n" +
		"event: message_stop\n" +
		"data: {\"type\":\"message_stop\"}" // 末帧无空行结尾
	r := newSSEReader(strings.NewReader(raw))

	ev, err := r.Next()
	if err != nil || ev.Name != "message_start" ||
		string(ev.Data) != "{\"type\":\"message_start\",\n\"x\":1}" {
		t.Fatalf("first frame wrong: %+v err=%v", ev, err)
	}
	ev, err = r.Next()
	if err != nil || string(ev.Data) != `{"type":"ping"}` {
		t.Fatalf("second frame wrong: %+v err=%v", ev, err)
	}
	ev, err = r.Next()
	if err != nil || ev.Name != "message_stop" {
		t.Fatalf("trailing frame without blank line lost: %+v err=%v", ev, err)
	}
	if _, err = r.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF, got %v", err)
	}
}

func TestSanitizeErrorMessage(t *testing.T) {
	got := sanitizeErrorMessage("  key sk-123 leaked sk-123  ", "sk-123", "")
	if strings.Contains(got, "sk-123") || got != "key *** leaked ***" {
		t.Fatalf("redaction failed: %q", got)
	}
	long := sanitizeErrorMessage(strings.Repeat("错", 600))
	if r := []rune(long); len(r) != 513 || !strings.HasSuffix(long, "…") {
		t.Fatalf("truncation failed: %d runes", len(r))
	}
}

func TestQueuedStreamSemantics(t *testing.T) {
	// 正常结束：事件 -> EventDone -> io.EOF。
	frames := [][]*StreamEvent{
		{{Type: EventTextDelta, Text: "a"}, {Type: EventTextDelta, Text: "b"}},
		nil, // ping 帧
	}
	st := newQueuedStream(io.NopCloser(strings.NewReader("")), func() ([]*StreamEvent, error) {
		if len(frames) == 0 {
			return nil, io.EOF
		}
		f := frames[0]
		frames = frames[1:]
		return f, nil
	})
	var types []EventType
	for {
		ev, err := st.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		types = append(types, ev.Type)
	}
	if len(types) != 3 || types[2] != EventDone {
		t.Fatalf("unexpected event sequence: %v", types)
	}

	// 出错：同帧事件先交付，错误随后返回，不发 EventDone。
	boom := errors.New("boom")
	st = newQueuedStream(io.NopCloser(strings.NewReader("")), func() ([]*StreamEvent, error) {
		return []*StreamEvent{{Type: EventTextDelta, Text: "x"}}, boom
	})
	if ev, err := st.Next(); err != nil || ev.Text != "x" {
		t.Fatalf("event before error lost: %+v err=%v", ev, err)
	}
	if _, err := st.Next(); !errors.Is(err, boom) {
		t.Fatalf("expected boom, got %v", err)
	}
	if _, err := st.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF after error, got %v", err)
	}
}
