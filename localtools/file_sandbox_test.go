package localtools

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileSandboxBlocksTraversal(t *testing.T) {
	root := t.TempDir()
	sb := NewFileSandbox(root)
	rf := &ReadFile{FileSandbox: sb}

	_, err := rf.Execute(context.Background(), `{"path":"../outside.txt"}`)
	if err == nil || !strings.Contains(err.Error(), "访问被拒绝") {
		t.Fatalf("expected traversal rejection, got %v", err)
	}

	target := filepath.Join(root, "ok.txt")
	if err := os.WriteFile(target, []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := rf.Execute(context.Background(), `{"path":"ok.txt"}`)
	if err != nil || !strings.Contains(out, "hello") {
		t.Fatalf("expected ok.txt read, got out=%q err=%v", out, err)
	}
}

func TestRunCommandBlocksShellInterpreters(t *testing.T) {
	rc := NewRunCommand(t.TempDir())
	for _, cmd := range []string{"powershell", "cmd", "sh", "bash", "python", "rm"} {
		_, err := rc.Execute(context.Background(), `{"command":"`+cmd+`","args":"-c echo hi"}`)
		if err == nil {
			t.Fatalf("expected command %q to be blocked", cmd)
		}
	}
}

// TestRunCommandRejectsPathCommand 防止白名单绕过：
// 旧实现用 filepath.Base 剥掉路径，任意路径上的同名程序都能冒充白名单成员被执行。
func TestRunCommandRejectsPathCommand(t *testing.T) {
	rc := NewRunCommand(t.TempDir())
	bad := []string{
		`C:\Windows\System32\whoami.exe`,
		`../../fake/git`,
		`.\git.exe`,
		`/usr/bin/go`,
		`subdir/go.exe`,
		"g it",
	}
	for _, cmd := range bad {
		payload, _ := json.Marshal(map[string]string{"command": cmd})
		_, err := rc.Execute(context.Background(), string(payload))
		if err == nil || !strings.Contains(err.Error(), "白名单") {
			t.Fatalf("带路径/空白的命令 %q 必须被白名单拒绝，实际: %v", cmd, err)
		}
	}
	for _, cmd := range []string{"go", "git", "npm"} {
		if !rc.isAllowed(cmd) {
			t.Fatalf("正常白名单命令 %q 被误伤", cmd)
		}
	}
}

func TestRunCommandSplitsInlineArgsSafely(t *testing.T) {
	// 选本机 PATH 上真有的白名单工具验证内联拆分：写死 go 时，
	// go 不在 PATH（如仅装在 ~/workspace/tools）或位于 Linux
	// bwrap 沙箱未绑定的目录（只绑 /usr、/bin、/lib）都会误报失败。
	tool := ""
	for _, cand := range []string{"git", "go"} {
		if _, err := exec.LookPath(cand); err == nil {
			tool = cand
			break
		}
	}
	if tool == "" {
		t.Skip("PATH 上无 git/go，跳过内联参数执行验证")
	}
	rc := NewRunCommand(t.TempDir())
	payload, _ := json.Marshal(map[string]string{"command": tool + " version"})
	out, err := rc.Execute(context.Background(), string(payload))
	if err != nil || !strings.Contains(out, tool+" version") {
		t.Fatalf("expected inline '%s version' to succeed, got out=%q err=%v", tool, out, err)
	}

	for _, bad := range []string{
		`{"command":"powershell -c echo hi"}`,
		`{"command":"/usr/bin/go version"}`,
		`{"command":"rm -rf tmp"}`,
	} {
		if _, err := rc.Execute(context.Background(), bad); err == nil {
			t.Fatalf("expected %s to remain blocked", bad)
		}
	}
}
