package agent

import (
	"encoding/json"
	"strings"
	"testing"
)

// P1 Agent 拆分边界：AgentConfig/PermissionGate 匿名嵌入后，
// 三端直赋/字面量构造与 JSON 扁平键集合必须与拆分前一致。
func TestAgentSplitJSONBoundary(t *testing.T) {
	ag := &Agent{Model: "m1", WorkDir: "/tmp/w", PermissionMode: PermissionFast}
	ag.SystemPrompt = "sp"
	ag.BaseUrl = "https://example.invalid"
	ag.ApiKey = "k"
	ag.MaxStep = 7
	ag.AvailableModels = []string{"m1", "m2"}
	ag.Messages = []Message{{Role: "system", Message: "sp"}}

	b, err := json.Marshal(ag)
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(b, &keys); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"systemPrompt", "model", "baseUrl", "apiKey", "max_step",
		"work_dir", "PermissionMode", "AvailableModels", "messages",
	} {
		if _, ok := keys[want]; !ok {
			t.Errorf("JSON 缺键 %q: %s", want, b)
		}
	}
	for _, banned := range []string{"AgentConfig", "PermissionGate"} {
		if _, ok := keys[banned]; ok {
			t.Errorf("JSON 不应出现嵌套键 %q: %s", banned, b)
		}
	}
	if strings.Contains(string(b), `"sessionAllowed"`) {
		t.Errorf("会话白名单不应序列化: %s", b)
	}

	var back Agent
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Model != "m1" || back.WorkDir != "/tmp/w" ||
		back.PermissionMode != PermissionFast || back.MaxStep != 7 ||
		len(back.AvailableModels) != 2 {
		t.Fatalf("JSON 往返丢失配置: %+v", back.AgentConfig)
	}
}

func TestConfigSnapshotIsCopy(t *testing.T) {
	ag := &Agent{Model: "m1"}
	ag.AvailableModels = []string{"m1"}
	snap := ag.ConfigSnapshot()
	snap.Model = "changed"
	snap.AvailableModels[0] = "changed"
	if ag.Model != "m1" || ag.AvailableModels[0] != "m1" {
		t.Fatalf("快照改写污染 Agent 配置: %+v", ag.AgentConfig)
	}
}

// needsConfirm 与 presenter 审批语义对齐：L2 逐次必审不可记住，
// L1 按模式/白名单/fast 整会话放行。
func TestPermissionGateNeedsConfirm(t *testing.T) {
	l1 := PolicyDecision{Tier: RiskL1Elevated, AllowSessionTrust: true, ScopeKey: "write_file:workspace"}
	l2 := PolicyDecision{Tier: RiskL2Critical, AllowSessionTrust: true}

	cases := []struct {
		name  string
		setup func(g *PermissionGate)
		dec   PolicyDecision
		want  bool
	}{
		{"L2 auto 仍必审", func(g *PermissionGate) { g.PermissionMode = PermissionAuto }, l2, true},
		{"L2 白名单仍必审", func(g *PermissionGate) { g.AllowToolForSession("run_command") }, l2, true},
		{"L1 auto 放行", func(g *PermissionGate) { g.PermissionMode = PermissionAuto }, l1, false},
		{"L1 ask 未授权必审", func(g *PermissionGate) {}, l1, true},
		{"L1 ask 工具白名单放行", func(g *PermissionGate) { g.AllowToolForSession("write_file") }, l1, false},
		{"L1 ask 作用域白名单放行", func(g *PermissionGate) { g.AllowScopeForSession("write_file:workspace") }, l1, false},
		{"L1 fast 已整会话放行", func(g *PermissionGate) {
			g.PermissionMode = PermissionFast
			g.GrantFastL1ForSession()
		}, l1, false},
		{"L1 fast 未授权必审", func(g *PermissionGate) { g.PermissionMode = PermissionFast }, l1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := &PermissionGate{}
			tc.setup(g)
			tool := "write_file"
			if tc.dec.Tier == RiskL2Critical {
				tool = "run_command"
			}
			got, _ := g.needsConfirm(tc.dec, tool)
			if got != tc.want {
				t.Fatalf("needsConfirm = %v, want %v", got, tc.want)
			}
		})
	}

	g := &PermissionGate{}
	if g.rememberable(l2) {
		t.Fatal("L2 不可记住（presenter Rememberable 恒假）")
	}
	if !g.rememberable(l1) {
		t.Fatal("可会话信任的 L1 应可记住")
	}
	if g.rememberable(PolicyDecision{Tier: RiskL1Elevated}) {
		t.Fatal("AllowSessionTrust=false 的 L1 不可记住")
	}
}
