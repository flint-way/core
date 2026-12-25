package context

import (
	stdctx "context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flint-way/core/tool"
	"github.com/flint-way/core/types"
)

func TestCompilePrefixStabilityAndCacheControl(t *testing.T) {
	in1 := CompileInput{
		SystemPrompt:      "You are Flintway.",
		AgentMD:           "Follow clean Go.",
		SkillsIndex:       "skill-a: lint",
		EnablePromptCache: true,
		ToolDefs: []tool.ToolDefinition{
			{Name: "z_tool"},
			{Name: "a_tool"},
		},
		Experiences:  "exp-v1",
		TodoReminder: "todo-1",
	}
	in2 := in1
	in2.ToolDefs = []tool.ToolDefinition{{Name: "a_tool"}, {Name: "z_tool"}}
	in2.Experiences = "exp-v2-changed"
	in2.RAGSnippets = "rag-added"
	in2.MilestoneState = "milestone-2"

	c1, err := Compile(stdctx.Background(), in1, DefaultBudget())
	if err != nil {
		t.Fatalf("Compile 1 failed: %v", err)
	}
	c2, err := Compile(stdctx.Background(), in2, DefaultBudget())
	if err != nil {
		t.Fatalf("Compile 2 failed: %v", err)
	}

	if c1.PrefixHash != c2.PrefixHash {
		t.Fatalf("PrefixHash changed when only dynamic tail or tool order changed: %s vs %s", c1.PrefixHash, c2.PrefixHash)
	}
	if len(c1.PrefixBlocks) != 3 || c1.PrefixBlocks[2].CacheControl != "ephemeral" {
		t.Fatalf("expected cache_control ephemeral on last prefix block, got %+v", c1.PrefixBlocks)
	}
	if c1.SortedTools[0].Name != "a_tool" || c1.SortedTools[1].Name != "z_tool" {
		t.Fatalf("tools not sorted deterministically: %+v", c1.SortedTools)
	}
	if len(c2.Messages) == 0 || !strings.Contains(c2.Messages[len(c2.Messages)-1].Message, "rag-added") {
		t.Fatalf("expected dynamic tail note at end of messages, got %+v", c2.Messages)
	}
}

func TestCompileThreeTierCompaction(t *testing.T) {
	scratchDir := t.TempDir()
	hugeOut := strings.Repeat("A", 1200)

	longLine := strings.Repeat("ok ", 85)
	history := []types.Message{
		{Role: "user", Message: "turn 1 " + strings.Repeat("ctx ", 160)},
		{Role: "assistant", ToolCalls: []types.ToolCall{{ID: "t1", Function: types.Function{Name: "read"}}}},
		{Role: "tool", ToolCallID: "t1", Message: hugeOut},
		{Role: "user", Message: "turn 2 " + strings.Repeat("ctx ", 160)},
		{Role: "assistant", ToolCalls: []types.ToolCall{{ID: "t2", Function: types.Function{Name: "read2"}}}},
		{Role: "tool", ToolCallID: "t2", Message: longLine},
		{Role: "user", Message: "turn 3 " + strings.Repeat("ctx ", 160)},
		{Role: "assistant", ToolCalls: []types.ToolCall{{ID: "t3", Function: types.Function{Name: "bash"}}}},
		{Role: "tool", ToolCallID: "t3", Message: "error: build failed on line 10"},
		{Role: "user", Message: "turn 4"},
		{Role: "assistant", Message: "fixing now"},
	}

	budget := Budget{
		MaxTokens:       700,
		ToolSpillChars:  300,
		KeepRecentTurns: 1,
	}

	summaryCalled := false
	compiled, err := Compile(stdctx.Background(), CompileInput{
		SystemPrompt: "sys",
		History:      history,
		ScratchDir:   scratchDir,
		Summarizer: func(_ stdctx.Context, older []types.Message) (string, error) {
			summaryCalled = true
			return "[Custom Summary] older_count=" + string(rune('0'+len(older))), nil
		},
	}, budget)
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}

	if compiled.Stats.Tier1Spilled != 1 {
		t.Fatalf("expected Tier1Spilled=1, got %d", compiled.Stats.Tier1Spilled)
	}
	if _, err := os.Stat(filepath.Join(scratchDir, "t1.txt")); err != nil {
		t.Fatalf("expected spilled file t1.txt to exist: %v", err)
	}
	if compiled.Stats.Tier2Folded == 0 && !compiled.Stats.Tier3Summarized {
		t.Fatalf("expected Tier2 or Tier3 compaction to trigger, stats=%+v", compiled.Stats)
	}
	if compiled.Stats.Tier3Summarized && !summaryCalled {
		t.Fatalf("expected custom Summarizer to be called on Tier3")
	}
}
