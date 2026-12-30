//go:build linux

package platform

import (
	"context"
	"strings"
	"sync"
	"testing"
)

func withProbeLevel(t *testing.T, level linuxSandboxLevel) {
	t.Helper()
	oldProbe, oldOnce, oldLevel := probeBwrapLevel, probeOnce, probeLevel
	probeBwrapLevel = func() linuxSandboxLevel { return level }
	probeOnce = &sync.Once{}
	t.Cleanup(func() { probeBwrapLevel, probeOnce, probeLevel = oldProbe, oldOnce, oldLevel })
}

func TestSandboxDegradeLevels(t *testing.T) {
	cases := []struct {
		level      linuxSandboxLevel
		capability string
		wantBwrap  bool
		wantUnshar bool
	}{
		{levelBwrapFull, "linux-bubblewrap", true, true},
		{levelBwrapNoNet, "linux-bubblewrap-nonet", true, false},
		{levelBasic, "linux-basic", false, false},
	}
	for _, c := range cases {
		withProbeLevel(t, c.level)
		if got := SandboxCapability(); got != c.capability {
			t.Errorf("level %v capability = %q, want %q", c.level, got, c.capability)
		}
		cmd := WrapSandboxCommand(context.Background(),
			SandboxOptions{WorkDir: t.TempDir()}, "/bin/echo", "hi")
		joined := strings.Join(cmd.Args, " ")
		if c.wantBwrap && !strings.Contains(cmd.Path, "bwrap") {
			// bwrap 不在 PATH 的机器上无法验证包装，跳过
			t.Skip("bwrap not in PATH")
		}
		if !c.wantBwrap && strings.Contains(cmd.Path, "bwrap") {
			t.Errorf("level %v should not use bwrap: %s", c.level, joined)
		}
		if got := strings.Contains(joined, "--unshare-net"); got != c.wantUnshar {
			t.Errorf("level %v unshare-net = %v, want %v (%s)", c.level, got, c.wantUnshar, joined)
		}
	}
}

func TestSandboxProbeRunsOnce(t *testing.T) {
	calls := 0
	oldProbe, oldOnce, oldLevel := probeBwrapLevel, probeOnce, probeLevel
	probeBwrapLevel = func() linuxSandboxLevel { calls++; return levelBasic }
	probeOnce = &sync.Once{}
	t.Cleanup(func() { probeBwrapLevel, probeOnce, probeLevel = oldProbe, oldOnce, oldLevel })
	_ = SandboxCapability()
	_ = SandboxCapability()
	if calls != 1 {
		t.Errorf("probe calls = %d, want 1", calls)
	}
}
