package localtools_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestAgentDoesNotImportLocaltools 守卫架构边界：agent 内核不得依赖
// 本地工具实现，工具只能由 cli/app 组装注入。扫描 ../agent 下全部
// Go 文件的 import（含测试文件），发现引用即失败。
func TestAgentDoesNotImportLocaltools(t *testing.T) {
	const forbidden = "github.com/flint-way/core/localtools"
	root := filepath.Join("..", "agent")
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err == nil && p == forbidden {
				t.Errorf("%s imports %s: agent 内核禁止依赖 localtools，工具须由 cli/app 注入", path, forbidden)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan agent imports: %v", err)
	}
}
