package proactive

import (
	"context"
	"testing"
	"time"
)

var gateNow = time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

func hist(body string, ago time.Duration) Delivery {
	return Delivery{Body: body, Hash: ContentHash(body), CreatedAt: gateNow.Add(-ago)}
}

func TestRuleGate(t *testing.T) {
	cases := []struct {
		name    string
		cfg     GateConfig
		output  string
		now     time.Time
		history []Delivery
		allow   bool
		code    string
	}{
		{name: "ok no history", output: "有新消息", allow: true, code: "ok"},
		{name: "empty suppressed", output: "  \n ", allow: false, code: "empty"},
		{name: "empty allowed", cfg: GateConfig{AllowEmpty: true}, output: "", allow: true, code: "ok"},
		{name: "duplicate of last", output: "简报", history: []Delivery{hist("简报", time.Hour)}, allow: false, code: "duplicate"},
		{name: "duplicate whitespace-insensitive", output: " 简报 \n", history: []Delivery{hist("简报", time.Hour)}, allow: false, code: "duplicate"},
		{name: "duplicate outside window allowed", cfg: GateConfig{DedupWindow: time.Hour},
			output: "简报", history: []Delivery{hist("简报", 2*time.Hour)}, allow: true, code: "ok"},
		{name: "different content ok", output: "新简报", history: []Delivery{hist("旧简报", time.Minute)}, allow: true, code: "ok"},
		{name: "quiet hours", cfg: GateConfig{QuietHours: &QuietHours{StartHour: 12, EndHour: 13}},
			output: "x", allow: false, code: "quiet_hours"},
		{name: "min interval", cfg: GateConfig{MinInterval: 30 * time.Minute},
			output: "x", history: []Delivery{hist("y", 10*time.Minute)}, allow: false, code: "min_interval"},
		{name: "min interval passed", cfg: GateConfig{MinInterval: 30 * time.Minute},
			output: "x", history: []Delivery{hist("y", 31*time.Minute)}, allow: true, code: "ok"},
		{name: "rate limit", cfg: GateConfig{RateLimit: 2, RateWindow: time.Hour},
			output: "x", history: []Delivery{hist("a", time.Minute), hist("b", 2*time.Minute)}, allow: false, code: "rate_limit"},
		{name: "rate limit window passed", cfg: GateConfig{RateLimit: 2, RateWindow: time.Hour},
			output: "x", history: []Delivery{hist("a", 61*time.Minute), hist("b", 62*time.Minute)}, allow: true, code: "ok"},
		{name: "empty beats quiet", cfg: GateConfig{QuietHours: &QuietHours{StartHour: 12, EndHour: 13}},
			output: "", allow: false, code: "empty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := tc.now
			if now.IsZero() {
				now = gateNow
			}
			d := NewRuleGate(tc.cfg).Judge(context.Background(), Candidate{
				Output: tc.output, Now: now, History: tc.history,
			})
			if d.Allow != tc.allow || d.Code != tc.code {
				t.Fatalf("got %+v, want allow=%v code=%s", d, tc.allow, tc.code)
			}
			if d.Reason == "" {
				t.Fatal("decision reason must not be empty")
			}
		})
	}
}

func TestQuietHoursWrapMidnight(t *testing.T) {
	q := &QuietHours{StartHour: 23, EndHour: 7}
	at := func(h int) time.Time { return time.Date(2026, 12, 28, h, 30, 0, 0, time.UTC) }
	for h, want := range map[int]bool{22: false, 23: true, 0: true, 6: true, 7: false, 12: false} {
		if got := q.Contains(at(h)); got != want {
			t.Errorf("hour %d: got %v want %v", h, got, want)
		}
	}
	var nilQ *QuietHours
	if nilQ.Contains(at(23)) {
		t.Error("nil QuietHours must not contain")
	}
	if (&QuietHours{StartHour: 9, EndHour: 9}).Contains(at(9)) {
		t.Error("start==end means disabled")
	}
	// Location 生效：UTC 16:30 = UTC+8 次日 00:30，落在 23-7 内。
	q8 := &QuietHours{StartHour: 23, EndHour: 7, Location: time.FixedZone("CST", 8*3600)}
	if !q8.Contains(time.Date(2026, 12, 28, 16, 30, 0, 0, time.UTC)) {
		t.Error("location conversion failed")
	}
}

func TestMemoryStoreCapAndOrder(t *testing.T) {
	s := NewMemoryStore(2)
	ctx := context.Background()
	for _, body := range []string{"a", "b", "c"} {
		if err := s.Append(ctx, Delivery{Body: body}); err != nil {
			t.Fatal(err)
		}
	}
	if s.Len() != 2 {
		t.Fatalf("len=%d want 2", s.Len())
	}
	recent, _ := s.Recent(ctx, 0)
	if len(recent) != 2 || recent[0].Body != "c" || recent[1].Body != "b" {
		t.Fatalf("recent order wrong: %+v", recent)
	}
	one, _ := s.Recent(ctx, 1)
	if len(one) != 1 || one[0].Body != "c" {
		t.Fatalf("limit wrong: %+v", one)
	}
}
