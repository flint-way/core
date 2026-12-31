// presenter-tsgen 生成 app/web 共享的 presenter TS 类型。
//
// 用法（在 core 仓库根）：
//
//	go run ./cmd/presenter-tsgen \
//	  presenter/presenter.gen.ts \
//	  ../app/frontend/src/lib/presenter.gen.ts \
//	  ../web/frontend/src/lib/presenter.gen.ts
//
// 三处输出字节一致；无参数时打印到 stdout。
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/flint-way/core/presenter"
)

func main() {
	out := presenter.GenerateTS()
	if len(os.Args) == 1 {
		fmt.Print(out)
		return
	}
	for _, path := range os.Args[1:] {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if err := os.WriteFile(path, []byte(out), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("wrote", path)
	}
}
