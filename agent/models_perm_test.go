package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// models.json 含 APIKey 明文：新写 0600、配置目录 0700，存量
// 0644/0755 文件在加载/保存时修正。Windows 上 Chmod 仅映射只读位，
// 权限位断言不适用，整组跳过。
func skipWindowsPerm(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows 权限语义不同（Chmod 仅只读位），跳过权限位断言")
	}
}

func assertPerm(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s perm = %o, want %o", path, got, want)
	}
}

// 存量 0644 文件 + 0755 .flintway 目录：EnableModelStore 加载即收紧，
// 不必等下一次保存。
func TestEnableModelStoreTightensExistingPerms(t *testing.T) {
	skipWindowsPerm(t)
	dir := filepath.Join(t.TempDir(), ".flintway")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil { // 抵消 umask 差异，确保存量状态
		t.Fatal(err)
	}
	path := filepath.Join(dir, "models.json")
	if err := os.WriteFile(path, []byte(`{"current":"m1","models":["m1"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}

	ag := NewAgent()
	if err := ag.EnableModelStore(path); err != nil {
		t.Fatalf("EnableModelStore: %v", err)
	}
	assertPerm(t, path, 0o600)
	assertPerm(t, dir, 0o700)
}

// 保存路径：存量松权限文件/目录、以及上次崩溃残留的 0644 .tmp，
// 写完都必须是 0600/0700。
func TestSaveModelsTightensPerms(t *testing.T) {
	skipWindowsPerm(t)
	dir := filepath.Join(t.TempDir(), ".flintway")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "models.json")
	ag := NewAgent()
	if err := ag.EnableModelStore(path); err != nil {
		t.Fatalf("EnableModelStore: %v", err)
	}
	// Enable 之后再把目录/残留 tmp 放松，模拟存量状态，验证保存路径本身收紧。
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".tmp", []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path+".tmp", 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ag.AddModel(ModelEndpoint{Model: "m1", APIKey: "sk-test"}); err != nil {
		t.Fatalf("AddModel: %v", err)
	}
	assertPerm(t, path, 0o600)
	assertPerm(t, dir, 0o700)
}

// 自选路径（非 flintway 目录）：文件照样 0600，但不误改用户目录权限。
func TestModelStoreCustomPathKeepsDirPerm(t *testing.T) {
	skipWindowsPerm(t)
	dir := filepath.Join(t.TempDir(), "custom")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "models.json")
	ag := NewAgent()
	if err := ag.EnableModelStore(path); err != nil {
		t.Fatalf("EnableModelStore: %v", err)
	}
	if err := ag.SaveModels(); err != nil {
		t.Fatalf("SaveModels: %v", err)
	}
	assertPerm(t, path, 0o600)
	assertPerm(t, dir, 0o755)
}
