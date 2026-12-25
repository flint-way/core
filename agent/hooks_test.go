package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLoadHooksConfigAndRun(t *testing.T) {
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, ".flintway")
	if err := os.MkdirAll(cfgDir, 0755); err != nil {
		t.Fatal(err)
	}

	blockCmd := "echo blocked by policy >&2 && exit 1"
	postCmd := "echo post-ok"
	if runtime.GOOS == "windows" {
		blockCmd = "echo blocked by policy 1>&2 & exit /b 1"
		postCmd = "echo post-ok"
	}

	raw := `{
  "hooks": {
    "PreToolUse": [
      {"matcher": "^write_file$", "command": "` + strings.ReplaceAll(blockCmd, `"`, `\"`) + `"}
    ],
    "PostToolUse": [
      {"matcher": "^edit_file$", "command": "` + strings.ReplaceAll(postCmd, `"`, `\"`) + `"}
    ]
  }
}`
	if err := os.WriteFile(filepath.Join(cfgDir, "hooks.json"), []byte(raw), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := LoadHooksConfig(dir)
	engine := NewHookEngine(dir, cfg)

	// 1. PreToolUse 命中 write_file 并返回非零 -> Blocked
	res, err := engine.Run(context.Background(), HookPreToolUse, "write_file", `{"path":"a.go"}`)
	if err != nil {
		t.Fatalf("Run PreToolUse failed: %v", err)
	}
	if !res.Blocked || !strings.Contains(res.Reason, "blocked by policy") {
		t.Fatalf("expected PreToolUse blocked with reason, got: %+v", res)
	}

	// 2. PreToolUse 未命中 read_file -> 不拦截
	res2, err := engine.Run(context.Background(), HookPreToolUse, "read_file", `{"path":"a.go"}`)
	if err != nil || res2.Blocked {
		t.Fatalf("read_file should not be blocked, got: %+v err=%v", res2, err)
	}

	// 3. PostToolUse 命中 edit_file -> 捕获 stdout
	res3, err := engine.Run(context.Background(), HookPostToolUse, "edit_file", `{}`)
	if err != nil {
		t.Fatalf("Run PostToolUse failed: %v", err)
	}
	if !strings.Contains(res3.Output, "post-ok") {
		t.Fatalf("expected post-ok in output, got: %q", res3.Output)
	}
}

// TestHookPreCompactBlocks 验证 PreCompact 钩子非零退出时 Blocked=true，其余事件非零退出仅告警。
func TestHookPreCompactBlocks(t *testing.T) {
	dir := t.TempDir()
	blockCmd := "echo no-compaction >&2 && exit 1"
	warnCmd := "echo stop-noted"
	if runtime.GOOS == "windows" {
		blockCmd = "echo no-compaction 1>&2 & exit /b 1"
	}
	raw := `{
  "hooks": {
    "PreCompact": [{"matcher": "", "command": "` + strings.ReplaceAll(blockCmd, `"`, `\"`) + `"}],
    "Stop":       [{"matcher": "", "command": "` + strings.ReplaceAll(warnCmd, `"`, `\"`) + `"}]
  }
}`
	if err := os.WriteFile(filepath.Join(dir, "hooks.json"), []byte(raw), 0644); err != nil {
		t.Fatal(err)
	}
	var cfg HooksConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	engine := NewHookEngine(dir, &cfg)

	res, _ := engine.Run(context.Background(), HookPreCompact, "compact", `{}`)
	if !res.Blocked || !strings.Contains(res.Reason, "no-compaction") {
		t.Fatalf("PreCompact should block, got %+v", res)
	}
	res2, _ := engine.Run(context.Background(), HookStop, "stop", `{}`)
	if res2.Blocked {
		t.Fatalf("Stop non-zero must not set Blocked, got %+v", res2)
	}
}

// TestLoadHooksConfigWarnsUnknownEvent 验证未知事件键被忽略且已知事件正常合并。
func TestLoadHooksConfigWarnsUnknownEvent(t *testing.T) {
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, ".flintway")
	if err := os.MkdirAll(cfgDir, 0755); err != nil {
		t.Fatal(err)
	}
	raw := `{
  "hooks": {
    "NotARealEvent": [{"matcher": "", "command": "echo x"}],
    "Stop": [{"matcher": "", "command": "echo stop-ok"}]
  }
}`
	if err := os.WriteFile(filepath.Join(cfgDir, "hooks.json"), []byte(raw), 0644); err != nil {
		t.Fatal(err)
	}
	cfg := LoadHooksConfig(dir)
	if _, ok := cfg.Hooks["NotARealEvent"]; ok {
		t.Fatalf("unknown event should be dropped, got %+v", cfg.Hooks)
	}
	if len(cfg.Hooks[HookStop]) != 1 {
		t.Fatalf("known Stop hook should be kept, got %+v", cfg.Hooks)
	}
}
