package scheduler

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestParseScheduleCronAndAliases(t *testing.T) {
	base := time.Date(2026, 12, 25, 9, 12, 30, 0, time.UTC)

	sEvery, err := ParseSchedule("@every 5m")
	if err != nil {
		t.Fatalf("@every parse failed: %v", err)
	}
	if got := sEvery.Next(base); !got.Equal(base.Add(5 * time.Minute)) {
		t.Fatalf("@every Next = %v, want %v", got, base.Add(5*time.Minute))
	}

	sCron, err := ParseSchedule("15,45 */2 * * *")
	if err != nil {
		t.Fatalf("cron parse failed: %v", err)
	}
	// base is 09:12; */2 matches hours 0,2,4,6,8,10... so next is 10:15
	want := time.Date(2026, 12, 25, 10, 15, 0, 0, time.UTC)
	if got := sCron.Next(base); !got.Equal(want) {
		t.Fatalf("cron Next = %v, want %v", got, want)
	}

	sDaily, err := ParseSchedule("@daily")
	if err != nil {
		t.Fatalf("@daily parse failed: %v", err)
	}
	wantDaily := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	if got := sDaily.Next(base); !got.Equal(wantDaily) {
		t.Fatalf("@daily Next = %v, want %v", got, wantDaily)
	}

	if _, err := ParseSchedule("bad cron"); err == nil {
		t.Fatal("expected error for invalid cron")
	}
	if _, err := ParseSchedule("@every -1s"); err == nil {
		t.Fatal("expected error for negative duration")
	}
}

func TestSchedulerTickPanicRecoveryAndPersistence(t *testing.T) {
	now := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	var events []Event
	runs := 0

	sched := New(func(_ context.Context, job JobSpec) (string, error) {
		runs++
		if job.ID == "panic-job" {
			panic("boom")
		}
		return "ok:" + job.Prompt, nil
	})
	sched.SetClock(func() time.Time { return now })
	sched.SetOnEvent(func(ev Event) { events = append(events, ev) })

	if err := sched.Add(JobSpec{
		ID:       "briefing",
		Name:     "Morning Briefing",
		Schedule: "@every 1h",
		Prompt:   "summarize",
		Enabled:  true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := sched.Add(JobSpec{
		ID:       "panic-job",
		Name:     "Panic Test",
		Schedule: "@every 1h",
		Prompt:   "explode",
		Enabled:  true,
	}); err != nil {
		t.Fatal(err)
	}

	// Not due yet
	sched.Tick(context.Background())
	if runs != 0 {
		t.Fatalf("expected 0 runs before due time, got %d", runs)
	}

	// Advance clock by 1h -> both jobs due
	now = now.Add(time.Hour)
	sched.Tick(context.Background())
	if runs != 2 {
		t.Fatalf("expected 2 runs, got %d", runs)
	}

	j1, _ := sched.Get("briefing")
	if j1.LastStatus != "ok" || !j1.NextRunAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("unexpected briefing state: %+v", j1)
	}
	j2, _ := sched.Get("panic-job")
	if j2.LastStatus != "error" || j2.LastError == "" {
		t.Fatalf("expected recovered panic error status, got %+v", j2)
	}

	if err := sched.SetEnabled("panic-job", false); err != nil {
		t.Fatal(err)
	}
	out, err := sched.RunNow(context.Background(), "briefing")
	if err != nil || out != "ok:summarize" {
		t.Fatalf("RunNow failed: out=%q err=%v", out, err)
	}

	path := filepath.Join(t.TempDir(), "jobs.json")
	if err := sched.Save(path); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	reloaded := New(nil)
	if err := reloaded.Load(path); err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if len(reloaded.List()) != 2 {
		t.Fatalf("expected 2 reloaded jobs, got %d", len(reloaded.List()))
	}
	if len(events) < 4 {
		t.Fatalf("expected lifecycle events, got %d", len(events))
	}
}
