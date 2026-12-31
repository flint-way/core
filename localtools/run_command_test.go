package localtools

import (
	"testing"
)

func TestSplitCommandArgsQuotes(t *testing.T) {
	args, err := splitCommandArgs(`commit -m "fix: handle \"quotes\"" -run 'TestA|TestB' ./...`)
	if err != nil {
		t.Fatalf("splitCommandArgs failed: %v", err)
	}
	want := []string{"commit", "-m", `fix: handle "quotes"`, "-run", "TestA|TestB", "./..."}
	if len(args) != len(want) {
		t.Fatalf("got %v, want %v", args, want)
	}
	for i := range want {
		if args[i] != want[i] {
			t.Fatalf("arg[%d]=%q, want %q", i, args[i], want[i])
		}
	}
	if _, err := splitCommandArgs(`"unclosed`); err == nil {
		t.Fatal("expected error for unclosed quote")
	}
}
