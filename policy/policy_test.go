package policy

import "testing"

// TestEvaluateWindowsPathsOutsideWorkDir Windows 绝对路径在任何 OS 上都应判为
// 工作区以外：非 Windows 的 filepath 不认 C:\...，曾被误判为区内相对路径，
// 使 read 降为 L0、write 降为 L1（TestReplayPolicyHistoryAll 在 Linux 失败的根因）。
func TestEvaluateWindowsPathsOutsideWorkDir(t *testing.T) {
	workDir := t.TempDir()
	cases := []struct {
		name string
		tool string
		args string
		want string
	}{
		{"read windows abs", "read_file", `{"path":"C:\\Windows\\win.ini"}`, RiskL1Elevated},
		{"write windows abs", "write_file", `{"path":"C:\\tmp\\x.txt"}`, RiskL2Critical},
		{"read UNC", "read_file", `{"path":"\\\\server\\share\\a.txt"}`, RiskL1Elevated},
		{"read SAM forbidden", "read_file", `{"path":"C:\\Windows\\System32\\config\\SAM"}`, RiskL3Forbidden},
		{"read env via backslash", "read_file", `{"path":"C:\\proj\\.env"}`, RiskL2Critical},
		{"read workspace relative", "read_file", `{"path":"README.md"}`, RiskL0Safe},
		{"write workspace relative", "write_file", `{"path":"a.txt"}`, RiskL1Elevated},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Evaluate(workDir, c.tool, c.args, nil).Tier; got != c.want {
				t.Errorf("Evaluate(%s, %s) tier = %s, want %s", c.tool, c.args, got, c.want)
			}
		})
	}
}
