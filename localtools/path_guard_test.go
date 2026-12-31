package localtools

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestPathGuard_SensitiveAndSystemBoundaries(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no user home dir")
	}

	// 1. Sensitive credential dirs must be blocked even for read & Unrestricted sandbox
	sb := NewFileSandbox(t.TempDir())
	sb.Unrestricted = true

	sshKey := filepath.Join(home, ".ssh", "id_rsa")
	if _, err := ValidateSafeReadPath(sshKey); err == nil {
		t.Fatalf("expected .ssh path %s to be blocked", sshKey)
	}
	if _, err := sb.validatePath(sshKey); err == nil {
		t.Fatalf("expected Unrestricted sandbox to still block .ssh path %s", sshKey)
	}

	awsCreds := filepath.Join(home, ".aws", "credentials")
	if _, err := ValidateSafeReadPath(awsCreds); err == nil {
		t.Fatalf("expected .aws path %s to be blocked", awsCreds)
	}

	if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
		flintCfg := filepath.Join(cfgDir, "flintway", "mcp_servers.json")
		if _, err := ValidateSafeReadPath(flintCfg); err == nil {
			t.Fatalf("expected flintway config path %s to be blocked", flintCfg)
		}
	}

	// 2. System write roots & bare drive/home dir must be blocked
	if runtime.GOOS == "windows" {
		for _, bad := range []string{
			`C:\Windows\System32\drivers\etc\hosts`,
			`C:\Program Files\MyApp\test.txt`,
			`C:\`,
		} {
			if _, err := ValidateSafeWritePath(bad); err == nil {
				t.Fatalf("expected system write path %s to be blocked", bad)
			}
		}
	}

	if _, err := ValidateSafeDirectoryOp(home); err == nil {
		t.Fatalf("expected bare user home %s to be blocked for directory ops", home)
	}

	// 3. Normal temp/project subdirectory must be allowed
	normalDir := t.TempDir()
	if _, err := ValidateSafeDirectoryOp(normalDir); err != nil {
		t.Fatalf("expected normal temp dir %s to be allowed, got: %v", normalDir, err)
	}
}

func TestPathGuard_ProcessOpenAndHotkey(t *testing.T) {
	// Protected processes
	for _, proc := range []string{"explorer", "explorer.exe", "lsass", "csrss", "flintway", "app"} {
		if !IsProtectedProcessName(proc) {
			t.Fatalf("expected %s to be protected", proc)
		}
	}
	if IsProtectedProcessName("notepad") {
		t.Fatal("expected notepad NOT to be protected")
	}

	// closeApp 的受保护进程拦截断言在 app/internal/tools（pc_control 属 app 专属）。

	// open_path executable block
	tmp := t.TempDir()
	if _, err := ValidateSafeOpenPath(filepath.Join(tmp, "payload.ps1")); err == nil {
		t.Fatal("expected .ps1 to be blocked in ValidateSafeOpenPath")
	}
	if _, err := ValidateSafeOpenPath(filepath.Join(tmp, "report.pdf")); err != nil {
		t.Fatalf("expected .pdf to be allowed in ValidateSafeOpenPath, got: %v", err)
	}

	// Hotkey safety
	if err := ValidateSafeHotkey("%{F4}"); err == nil {
		t.Fatal("expected Alt+F4 hotkey to be blocked")
	}
	if err := ValidateSafeHotkey("^s"); err != nil {
		t.Fatalf("expected Ctrl+S hotkey to be allowed, got: %v", err)
	}
}
