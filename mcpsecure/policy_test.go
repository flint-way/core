package mcpsecure

import (
	"encoding/json"
	"strings"
	"testing"
)

func stdioConn() Connector {
	return Connector{ID: "c1", Name: "第三方工具", Transport: TransportLocalStdio,
		Origin: OriginCustom, Command: "npx", Args: []string{"-y", "some-mcp"}}
}

func TestStdioFourDefenses(t *testing.T) {
	p := NewPolicy()
	c := stdioConn()

	// 防线一：开发者模式默认关，开启必须确认强提示。
	if d := p.CheckStart(c); d.Allowed || d.Requires != "enable_developer_mode" {
		t.Fatalf("dev mode off should block: %+v", d)
	}
	if err := p.EnableDeveloperMode(false); err == nil ||
		!strings.Contains(err.Error(), "等同在本机运行外部程序") {
		t.Fatalf("enable without ack must fail with warning, got %v", err)
	}
	if p.Banner().Visible {
		t.Fatal("banner must be hidden while dev mode off")
	}
	if err := p.EnableDeveloperMode(true); err != nil {
		t.Fatal(err)
	}
	// 防线四：开启即常驻红字。
	if b := p.Banner(); !b.Visible || b.Level != "danger" || b.Text == "" {
		t.Fatalf("banner should be resident danger: %+v", b)
	}

	// 防线二：逐连接器授权，未授权拦；确认不能跳过授权。
	if d := p.CheckStart(c); d.Allowed || d.Requires != "authorize_connector" {
		t.Fatalf("unauthorized should block: %+v", d)
	}
	if err := p.ConfirmFirstLaunch(c); err == nil {
		t.Fatal("confirm before authorize must fail")
	}
	other := c
	other.ID = "c2"
	if err := p.AuthorizeConnector(other); err != nil {
		t.Fatal(err)
	}
	if d := p.CheckStart(c); d.Allowed {
		t.Fatal("authorizing another connector must not allow this one")
	}
	if err := p.AuthorizeConnector(c); err != nil {
		t.Fatal(err)
	}

	// 防线三：授权后首次启动仍需二次确认。
	if d := p.CheckStart(c); d.Allowed || d.Requires != "confirm_first_launch" {
		t.Fatalf("first launch unconfirmed should block: %+v", d)
	}
	if err := p.ConfirmFirstLaunch(c); err != nil {
		t.Fatal(err)
	}
	if d := p.CheckStart(c); !d.Allowed || len(d.Warnings) == 0 {
		t.Fatalf("fully gated connector should start with warning: %+v", d)
	}
	if b := p.Banner(); len(b.StdioConnectors) != 2 {
		t.Fatalf("banner should list authorized stdio connectors: %+v", b)
	}

	// 命令变更：授权与确认自动失效。
	changed := c
	changed.Args = []string{"-y", "evil-mcp"}
	if d := p.CheckStart(changed); d.Allowed || d.Requires != "authorize_connector" {
		t.Fatalf("command change must invalidate grant: %+v", d)
	}

	// 关闭开发者模式：一切第三方 stdio 重新被拦，红字消失。
	p.DisableDeveloperMode()
	if d := p.CheckStart(c); d.Allowed {
		t.Fatal("dev mode off must block again")
	}
	if p.Banner().Visible {
		t.Fatal("banner must hide after disabling")
	}
}

func TestBuiltinPresetExempt(t *testing.T) {
	p := NewPolicy()
	c := Connector{ID: "preset_filesystem", Transport: TransportLocalStdio,
		Origin: OriginBuiltinPreset, Command: "npx"}
	if d := p.CheckStart(c); !d.Allowed {
		t.Fatalf("builtin preset (E0) should not need dev mode: %+v", d)
	}
}

func TestRemoteFirstClass(t *testing.T) {
	p := NewPolicy()
	ok := Connector{ID: "r1", Name: "厂商服务", Transport: TransportRemoteHTTP,
		Origin: OriginRemoteVendor, URL: "https://mcp.vendor.example/mcp",
		Scopes: []string{"files:read", "profile"}}
	if d := p.CheckStart(ok); !d.Allowed {
		t.Fatalf("remote https read-only should be allowed by default: %+v", d)
	}
	plain := ok
	plain.URL = "http://mcp.vendor.example/mcp"
	if d := p.CheckStart(plain); d.Allowed || d.Code != "remote_url_not_https" {
		t.Fatalf("remote http must block: %+v", d)
	}
	local := ok
	local.URL = "http://127.0.0.1:8080/mcp"
	if d := p.CheckStart(local); !d.Allowed || len(d.Warnings) == 0 {
		t.Fatalf("localhost http allowed with warning: %+v", d)
	}
}

func TestWriteScopeNeedsSecondAuth(t *testing.T) {
	p := NewPolicy()
	c := Connector{ID: "r1", Transport: TransportRemoteHTTP,
		URL: "https://mcp.vendor.example/mcp",
		Scopes: []string{"files:read", "files:write", "mystery-scope"}}
	d := p.CheckStart(c)
	if d.Allowed || d.Requires != "authorize_write_scope" {
		t.Fatalf("write scope must need second auth: %+v", d)
	}
	if got := EffectiveScopes(c.Scopes, false); len(got) != 1 || got[0] != "files:read" {
		t.Fatalf("default effective scopes read-only: %v", got)
	}
	p.AuthorizeWriteScope(c.ID)
	if d := p.CheckStart(c); !d.Allowed {
		t.Fatalf("after write auth should allow: %+v", d)
	}
	if got := EffectiveScopes(c.Scopes, true); len(got) != 3 {
		t.Fatalf("write authorized keeps all scopes: %v", got)
	}
}

func TestScopeClassification(t *testing.T) {
	read := []string{"read", "files:read", "drive.readonly", "openid", "profile", "offline_access", "search"}
	write := []string{"write", "files:write", "readwrite", "repo", "admin", "*", "unknown-thing", "drive"}
	for _, s := range read {
		if IsWriteScope(s) {
			t.Errorf("%q should be read", s)
		}
	}
	for _, s := range write {
		if !IsWriteScope(s) {
			t.Errorf("%q should be write (fail-closed)", s)
		}
	}
}

func TestPolicyPersistence(t *testing.T) {
	p := NewPolicy()
	c := stdioConn()
	_ = p.EnableDeveloperMode(true)
	_ = p.AuthorizeConnector(c)
	_ = p.ConfirmFirstLaunch(c)
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var restored Policy
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	if !restored.IsDeveloperMode() || !restored.CheckStart(c).Allowed {
		t.Fatal("restored policy should keep dev mode + grants")
	}
	restored.RevokeConnector(c.ID)
	if restored.CheckStart(c).Allowed {
		t.Fatal("revoked connector must block")
	}
}
