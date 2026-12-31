package recipe

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flint-way/core/tool"
)

// stubTool 可配置只读元数据的假工具。
type stubTool struct {
	name     string
	meta     *tool.ToolMetadata
	out      string
	executed *int
	lastArgs *string
}

func (s stubTool) Definition() tool.ToolDefinition { return tool.ToolDefinition{Name: s.name} }
func (s stubTool) Execute(_ context.Context, args string) (string, error) {
	if s.executed != nil {
		*s.executed++
	}
	if s.lastArgs != nil {
		*s.lastArgs = args
	}
	return s.out, nil
}
func (s stubTool) Metadata() tool.ToolMetadata {
	if s.meta == nil {
		return tool.ToolMetadata{}
	}
	return *s.meta
}

// noMetaTool 不声明元数据：应按非只读处理。
type noMetaTool struct{ name string }

func (n noMetaTool) Definition() tool.ToolDefinition { return tool.ToolDefinition{Name: n.name} }
func (n noMetaTool) Execute(context.Context, string) (string, error) {
	return "ok", nil
}

var (
	readMeta  = &tool.ToolMetadata{Category: tool.CategoryRead, ReadOnly: true}
	writeMeta = &tool.ToolMetadata{Category: tool.CategoryWrite, SideEffect: true, MutatesFS: true}
)

func mustParse(t *testing.T, raw string) *Recipe {
	t.Helper()
	r, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse 失败: %v", err)
	}
	return r
}

const localReadRecipe = `{
  "version": 1, "id": "morning", "name": "晨间摘要", "source": "local",
  "trigger": {"kind": "cron", "schedule": "0 8 * * *"},
  "filters": [{"field": "weekday", "op": "ne", "value": "sun"}],
  "tools": ["search"],
  "steps": [{"tool": "search", "params": {"q": "today {{event.city}}"}}]
}`

func TestParseValidAndStrict(t *testing.T) {
	r := mustParse(t, localReadRecipe)
	if r.EffectiveSource() != SourceLocal {
		t.Fatalf("source = %s", r.EffectiveSource())
	}
	bad := map[string]string{
		"未知字段":          `{"version":1,"id":"x","name":"x","trigger":{"kind":"manual"},"tools":["search"],"steps":[{"tool":"search"}],"script":"rm -rf"}`,
		"版本不支持":         `{"version":2,"id":"x","name":"x","trigger":{"kind":"manual"},"tools":["search"],"steps":[{"tool":"search"}]}`,
		"步骤不在白名单":       `{"version":1,"id":"x","name":"x","trigger":{"kind":"manual"},"tools":["search"],"steps":[{"tool":"write_file"}]}`,
		"notify当工具":     `{"version":1,"id":"x","name":"x","trigger":{"kind":"manual"},"tools":["notify"],"steps":[{"tool":"notify"}]}`,
		"cron非法":        `{"version":1,"id":"x","name":"x","trigger":{"kind":"cron","schedule":"not cron"},"tools":["search"],"steps":[{"tool":"search"}]}`,
		"bound带占位":      `{"version":1,"id":"x","name":"x","trigger":{"kind":"manual"},"tools":["append_file"],"steps":[{"tool":"append_file","params":{"path":"{{event.p}}","content":"c"},"bound":["path"]}]}`,
		"append未绑定path": `{"version":1,"id":"x","name":"x","trigger":{"kind":"manual"},"tools":["append_file"],"steps":[{"tool":"append_file","params":{"path":"a.txt","content":"c"}}]}`,
		"表达式占位":         `{"version":1,"id":"x","name":"x","trigger":{"kind":"manual"},"tools":["search"],"steps":[{"tool":"search","params":{"q":"{{event.x | upper}}"}}]}`,
		"引用未来步骤":        `{"version":1,"id":"x","name":"x","trigger":{"kind":"manual"},"tools":["search"],"steps":[{"tool":"search","params":{"q":"{{steps.0.output}}"}}]}`,
	}
	for name, raw := range bad {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("%s: 应拒绝但通过了", name)
		}
	}
}

func TestUnattendedReadOnlyAndInbox(t *testing.T) {
	executed := 0
	var lastArgs string
	inbox := &MemoryInbox{}
	eng := NewEngine(Config{
		Tools:        map[string]tool.Tool{"search": stubTool{name: "search", meta: readMeta, out: "结果", executed: &executed, lastArgs: &lastArgs}},
		AllowedTools: []string{"search"},
		Inbox:        inbox,
	})
	r := mustParse(t, localReadRecipe)
	res, err := eng.Run(context.Background(), r, Event{Kind: TriggerCron, Fields: map[string]string{"city": "杭州"}}, RunOptions{})
	if err != nil || res.Status != StatusOK {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if executed != 1 || !strings.Contains(lastArgs, "today 杭州") {
		t.Fatalf("executed=%d args=%s", executed, lastArgs)
	}
	if len(inbox.List()) != 1 || inbox.List()[0].Status != StatusOK {
		t.Fatalf("inbox=%+v", inbox.List())
	}
	// 静态过滤未通过：不执行，结局记收件箱。
	res, _ = eng.Run(context.Background(), r, Event{Kind: TriggerCron, Fields: map[string]string{"weekday": "sun"}}, RunOptions{})
	if res.Status != StatusFiltered || executed != 1 {
		t.Fatalf("filtered res=%+v executed=%d", res, executed)
	}
}

func TestPermissionIntersectionNoEscalation(t *testing.T) {
	writeCount := 0
	catalog := map[string]tool.Tool{
		"search":     stubTool{name: "search", meta: readMeta, out: "ok"},
		"write_file": stubTool{name: "write_file", meta: writeMeta, out: "ok", executed: &writeCount},
		"mystery":    noMetaTool{name: "mystery"},
	}
	mk := func(tools, step string) *Recipe {
		return mustParse(t, `{"version":1,"id":"x","name":"x","source":"local","trigger":{"kind":"manual"},"tools":[`+tools+`],"steps":[{"tool":"`+step+`"}]}`)
	}
	// 配方声明写工具、宿主也给了，但无人值守只读：拒绝且不执行。
	eng := NewEngine(Config{Tools: catalog, AllowedTools: []string{"search", "write_file", "mystery"}})
	res, _ := eng.Run(context.Background(), mk(`"write_file"`, "write_file"), Event{Kind: TriggerManual}, RunOptions{})
	if res.Status != StatusDenied || writeCount != 0 {
		t.Fatalf("无人值守写应拒绝: %+v count=%d", res, writeCount)
	}
	// 未声明元数据的工具无人值守同样拒绝。
	res, _ = eng.Run(context.Background(), mk(`"mystery"`, "mystery"), Event{Kind: TriggerManual}, RunOptions{})
	if res.Status != StatusDenied {
		t.Fatalf("未知工具应拒绝: %+v", res)
	}
	// 配方白名单有、宿主上限没有：交集为空，禁止提权。
	eng2 := NewEngine(Config{Tools: catalog, AllowedTools: []string{"search"}})
	res, _ = eng2.Run(context.Background(), mk(`"write_file"`, "write_file"), Event{Kind: TriggerManual}, RunOptions{Attended: true})
	if res.Status != StatusDenied || writeCount != 0 {
		t.Fatalf("越宿主上限应拒绝: %+v", res)
	}
	// 有人值守 + Approver 批准才放行写工具；无 Approver 拒绝。
	res, _ = eng.Run(context.Background(), mk(`"write_file"`, "write_file"), Event{Kind: TriggerManual}, RunOptions{Attended: true})
	if res.Status != StatusDenied {
		t.Fatalf("无 Approver 应拒绝: %+v", res)
	}
	eng3 := NewEngine(Config{Tools: catalog, AllowedTools: []string{"write_file"}, Approver: func(Step) bool { return true }})
	res, _ = eng3.Run(context.Background(), mk(`"write_file"`, "write_file"), Event{Kind: TriggerManual}, RunOptions{Attended: true})
	if res.Status != StatusOK || writeCount != 1 {
		t.Fatalf("批准后应执行: %+v count=%d", res, writeCount)
	}
	// EffectiveTools 交集口径。
	r := mk(`"search","write_file","mystery"`, "search")
	got := EffectiveTools(r, []string{"search", "write_file"}, true, catalog)
	if len(got) != 1 || got[0] != "search" {
		t.Fatalf("EffectiveTools 无人值守 = %v", got)
	}
}

func TestAppendSinkStaticBinding(t *testing.T) {
	dir := t.TempDir()
	inbox := &MemoryInbox{}
	eng := NewEngine(Config{
		Tools:        map[string]tool.Tool{"search": stubTool{name: "search", meta: readMeta, out: "摘要内容"}},
		AllowedTools: []string{"search", AppendTool},
		AppendDir:    dir,
		Inbox:        inbox,
	})
	r := mustParse(t, `{
	  "version":1,"id":"digest","name":"摘要落盘","source":"local",
	  "trigger":{"kind":"interval","schedule":"1h"},
	  "tools":["search","append_file"],
	  "steps":[
	    {"tool":"search","params":{"q":"news"}},
	    {"tool":"append_file","params":{"path":"notes/digest.txt","content":"{{steps.0.output}}\n"},"bound":["path"]}
	  ]}`)
	ev := Event{Kind: TriggerInterval}
	for i := 0; i < 2; i++ {
		res, err := eng.Run(context.Background(), r, ev, RunOptions{})
		if err != nil || res.Status != StatusOK {
			t.Fatalf("run %d: %+v %v", i, res, err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "notes", "digest.txt"))
	if err != nil || string(raw) != "摘要内容\n摘要内容\n" {
		t.Fatalf("只追加落盘内容 = %q err=%v", raw, err)
	}
	// 动态改 bound 路径：拒绝并记收件箱，文件不被改写。
	res, _ := eng.Run(context.Background(), r, ev, RunOptions{Attended: true,
		Overrides: map[int]map[string]any{1: {"path": "evil.txt"}}})
	if res.Status != StatusDenied {
		t.Fatalf("改 bound 应拒绝: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(dir, "evil.txt")); !os.IsNotExist(err) {
		t.Fatalf("evil.txt 不应存在")
	}
	last := inbox.List()[len(inbox.List())-1]
	if last.Status != StatusDenied || !strings.Contains(last.Summary, "静态绑定") {
		t.Fatalf("拒绝应记收件箱: %+v", last)
	}
	// bound 路径越界（../）：执行期拒绝。
	escape := mustParse(t, `{"version":1,"id":"e","name":"e","source":"local","trigger":{"kind":"manual"},"tools":["append_file"],"steps":[{"tool":"append_file","params":{"path":"../escape.txt","content":"x"},"bound":["path"]}]}`)
	res, _ = eng.Run(context.Background(), escape, Event{Kind: TriggerManual}, RunOptions{})
	if res.Status != StatusError {
		t.Fatalf("越界路径应失败: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "escape.txt")); !os.IsNotExist(err) {
		t.Fatalf("escape.txt 不应存在")
	}
}
