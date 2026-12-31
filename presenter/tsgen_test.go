package presenter

import (
	"os"
	"strings"
	"testing"
)

// 生成物与仓库内 presenter.gen.ts 必须一致（防手改/漏生成）；
// app/web 副本一致性由生成命令同源输出保证，提交前 sha256 核对。
func TestGenerateTSMatchesCommittedFile(t *testing.T) {
	got := GenerateTS()
	committed, err := os.ReadFile("presenter.gen.ts")
	if err != nil {
		t.Fatalf("read presenter.gen.ts: %v（先跑 go run ./cmd/presenter-tsgen）", err)
	}
	if string(committed) != got {
		t.Fatal("presenter.gen.ts 与 Go 类型不一致：重新运行 cmd/presenter-tsgen 生成，勿手改")
	}
	for name, vals := range tsEnums {
		for _, v := range vals {
			if !strings.Contains(got, "'"+v+"'") {
				t.Errorf("枚举 %s 的值 %q 未出现在生成物中", name, v)
			}
		}
	}
	for _, field := range []string{"attachment_refs?: PresenterRef[]", "detail_ref?: PresenterRef", "user_ref?: PresenterRef", "schema_version: number"} {
		if !strings.Contains(got, field) {
			t.Errorf("生成物缺字段 %s", field)
		}
	}
}
