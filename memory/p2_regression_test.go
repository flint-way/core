package memory

import (
	"sync"
	"testing"

	"github.com/flint-way/core/types"
)

// Get/List/Create 返回副本：外部篡改不影响 store 内部状态。
func TestMemoryStoreReturnsCopies(t *testing.T) {
	m := NewInMemoryMemoryStore()
	created := m.Create("原始标题")
	if err := m.AppendMessage(created.ID, types.Message{
		Role: "user", Message: "hello",
		Attachments: []types.Attachment{{Name: "a.txt", Metadata: map[string]string{"k": "v"}}},
	}); err != nil {
		t.Fatal(err)
	}
	// 篡改 Create 返回值。
	created.Title = "被篡改"
	created.Messages = append(created.Messages, types.Message{Role: "user", Message: "注入"})

	got, ok := m.Get(created.ID)
	if !ok {
		t.Fatal("Get 不到会话")
	}
	if got.Title != "原始标题" || len(got.Messages) != 1 {
		t.Fatalf("Create 返回共享指针，内部被篡改: %+v", got)
	}
	// 篡改 Get 返回值（含嵌套附件 metadata）。
	got.Title = "再篡改"
	got.Messages[0].Message = "改掉"
	got.Messages[0].Attachments[0].Metadata["k"] = "evil"
	got2, _ := m.Get(created.ID)
	if got2.Title != "原始标题" || got2.Messages[0].Message != "hello" ||
		got2.Messages[0].Attachments[0].Metadata["k"] != "v" {
		t.Fatalf("Get 返回共享指针，内部被篡改: %+v", got2)
	}
	// 篡改 List 返回值。
	list := m.List()
	if len(list) != 1 {
		t.Fatalf("List 长度 %d", len(list))
	}
	list[0].Title = "list 篡改"
	list[0].Messages[0].Message = "list 改"
	got3, _ := m.Get(created.ID)
	if got3.Title != "原始标题" || got3.Messages[0].Message != "hello" {
		t.Fatalf("List 返回共享指针，内部被篡改: %+v", got3)
	}
	// Save 存副本：保存后改入参不影响内部。
	ext := &Session{ID: "ext_1", Title: "外部", Messages: []types.Message{{Role: "user", Message: "x"}}}
	if err := m.Save(ext); err != nil {
		t.Fatal(err)
	}
	ext.Title = "保存后篡改"
	ext.Messages[0].Message = "y"
	gotExt, _ := m.Get("ext_1")
	if gotExt.Title != "外部" || gotExt.Messages[0].Message != "x" {
		t.Fatalf("Save 存了共享指针: %+v", gotExt)
	}
}

// 并发 Get/List 与 AppendMessage 无竞态（-race 覆盖）。
func TestMemoryStoreConcurrentReadWrite(t *testing.T) {
	m := NewInMemoryMemoryStore()
	s := m.Create("并发")
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_ = m.AppendMessage(s.ID, types.Message{Role: "user", Message: "m"})
			}
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if got, ok := m.Get(s.ID); ok {
					_ = len(got.Messages)
					got.Title = "读者本地改写"
				}
				_ = m.List()
			}
		}()
	}
	wg.Wait()
}
