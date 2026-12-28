package memory

import (
	"fmt"
	"testing"
	"time"

	"github.com/flint-way/core/types"
)

func TestNewInMemoryMemoryStore_ZeroDiskIO(t *testing.T) {
	store := NewInMemoryMemoryStore()
	if store.Dir != "" {
		t.Fatalf("expected empty Dir for in-memory store, got %q", store.Dir)
	}

	s := store.Create("初始会话")
	if s == nil || s.ID == "" {
		t.Fatal("Create returned nil or empty session")
	}

	if err := store.AppendMessage(s.ID, types.Message{Role: "user", Message: "hello"}); err != nil {
		t.Fatalf("AppendMessage failed: %v", err)
	}
	if err := store.ReplaceMessages(s.ID, []types.Message{
		{Role: "user", Message: "hello"},
		{Role: "assistant", Message: "hi"},
	}); err != nil {
		t.Fatalf("ReplaceMessages failed: %v", err)
	}
	if err := store.SetSummary(s.ID, "summary"); err != nil {
		t.Fatalf("SetSummary failed: %v", err)
	}
	if err := store.UpdateTitle(s.ID, "新标题"); err != nil {
		t.Fatalf("UpdateTitle failed: %v", err)
	}

	got, ok := store.Get(s.ID)
	if !ok {
		t.Fatalf("expected session %s to exist", s.ID)
	}
	if got.Title != "新标题" || got.Summary != "summary" || len(got.Messages) != 2 {
		t.Fatalf("unexpected session state: %+v", got)
	}

	if err := store.Delete(s.ID); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if _, ok := store.Get(s.ID); ok {
		t.Fatalf("expected session %s to be deleted", s.ID)
	}
}

func TestInMemoryMemoryStore_LoadSessionAndCloneIsolation(t *testing.T) {
	store := NewInMemoryMemoryStore()
	saveCalls := 0
	store.OnSave = func(_ *Session) {
		saveCalls++
	}

	fixedTime := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	input := &Session{
		ID:        "session_loaded_1",
		Title:     "Loaded",
		CreatedAt: fixedTime,
		UpdatedAt: fixedTime,
		Messages: []types.Message{
			{
				Role:    "user",
				Message: "original",
				Attachments: []types.Attachment{
					{Name: "doc.txt", Metadata: map[string]string{"k": "v"}},
				},
			},
		},
	}

	store.LoadSession(input)
	if saveCalls != 0 {
		t.Fatalf("LoadSession must not trigger OnSave, got %d calls", saveCalls)
	}

	// Mutate caller's input after LoadSession; stored session must stay isolated.
	input.Title = "MutatedOutside"
	input.Messages[0].Message = "mutated"
	input.Messages[0].Attachments[0].Metadata["k"] = "mutated"

	got, ok := store.Get("session_loaded_1")
	if !ok {
		t.Fatal("expected loaded session to be present")
	}
	if got.Title != "Loaded" || got.Messages[0].Message != "original" || got.Messages[0].Attachments[0].Metadata["k"] != "v" {
		t.Fatalf("stored session was mutated by caller: %+v", got)
	}

	// Invalid / unsafe sessions should be ignored safely.
	store.LoadSession(nil)
	store.LoadSession(&Session{ID: "../escape"})
	if len(store.List()) != 1 {
		t.Fatalf("expected 1 session, got %d", len(store.List()))
	}
}

func TestInMemoryMemoryStore_UpdateTitlePreservesUpdatedAt(t *testing.T) {
	store := NewInMemoryMemoryStore()
	fixedUpdatedAt := time.Date(2025, 3, 15, 8, 30, 0, 0, time.UTC)
	store.LoadSession(&Session{
		ID:        "session_title_1",
		Title:     "Old Title",
		CreatedAt: fixedUpdatedAt.Add(-time.Hour),
		UpdatedAt: fixedUpdatedAt,
		Messages:  []types.Message{},
	})

	var saved *Session
	store.OnSave = func(s *Session) {
		saved = s
	}

	if err := store.UpdateTitle("session_title_1", "New Title"); err != nil {
		t.Fatalf("UpdateTitle failed: %v", err)
	}
	got, ok := store.Get("session_title_1")
	if !ok {
		t.Fatal("session missing after UpdateTitle")
	}
	if got.Title != "New Title" {
		t.Fatalf("Title = %q, want %q", got.Title, "New Title")
	}
	if !got.UpdatedAt.Equal(fixedUpdatedAt) {
		t.Fatalf("UpdatedAt changed: got %v, want %v", got.UpdatedAt, fixedUpdatedAt)
	}
	if saved == nil || saved.Title != "New Title" || !saved.UpdatedAt.Equal(fixedUpdatedAt) {
		t.Fatalf("OnSave payload mismatch: %+v", saved)
	}

	if err := store.UpdateTitle("missing_session", "X"); err == nil {
		t.Fatal("expected error for missing session")
	}
}

func TestInMemoryMemoryStore_CallbacksReentrantAndCloned(t *testing.T) {
	store := NewInMemoryMemoryStore()

	errCh := make(chan error, 1)
	go func() {
		saveCount := 0
		deleteCount := 0
		var cbErr error

		store.OnSave = func(s *Session) {
			saveCount++
			// Re-entrant read calls must not deadlock.
			if _, ok := store.Get(s.ID); !ok && cbErr == nil {
				cbErr = fmt.Errorf("OnSave: store.Get(%q) failed", s.ID)
			}
			_ = store.List()

			// Mutating callback argument must not corrupt stored session.
			s.Title = "corrupted-by-callback"
			if len(s.Messages) > 0 {
				s.Messages[0].Message = "corrupted-msg"
				if len(s.Messages[0].Attachments) > 0 {
					s.Messages[0].Attachments[0].Metadata["k"] = "corrupted"
				}
			}

			// Re-entrant write call must not deadlock.
			if saveCount == 1 {
				if err := store.UpdateTitle(s.ID, "reentrant-title"); err != nil && cbErr == nil {
					cbErr = fmt.Errorf("OnSave re-entrant UpdateTitle failed: %w", err)
				}
			}
		}

		store.OnDelete = func(id string) {
			deleteCount++
			_ = store.List()
			if deleteCount == 1 {
				recreated := store.Create("after-delete")
				if (recreated == nil || recreated.ID == "") && cbErr == nil {
					cbErr = fmt.Errorf("OnDelete re-entrant Create failed")
				}
			}
		}

		s := store.Create("initial")
		if err := store.AppendMessage(s.ID, types.Message{
			Role:    "user",
			Message: "intact-msg",
			Attachments: []types.Attachment{
				{Name: "a.txt", Metadata: map[string]string{"k": "intact"}},
			},
		}); err != nil {
			errCh <- fmt.Errorf("AppendMessage failed: %w", err)
			return
		}

		got, ok := store.Get(s.ID)
		if !ok {
			errCh <- fmt.Errorf("session %q missing", s.ID)
			return
		}
		if got.Title != "reentrant-title" {
			errCh <- fmt.Errorf("Title = %q, want %q", got.Title, "reentrant-title")
			return
		}
		if len(got.Messages) != 1 || got.Messages[0].Message != "intact-msg" || got.Messages[0].Attachments[0].Metadata["k"] != "intact" {
			errCh <- fmt.Errorf("stored session corrupted by callback mutation: %+v", got.Messages)
			return
		}

		if err := store.Delete(s.ID); err != nil {
			errCh <- fmt.Errorf("Delete failed: %w", err)
			return
		}
		if deleteCount != 1 {
			errCh <- fmt.Errorf("deleteCount = %d, want 1", deleteCount)
			return
		}
		if len(store.List()) != 1 {
			errCh <- fmt.Errorf("expected 1 recreated session, got %d", len(store.List()))
			return
		}
		errCh <- cbErr
	}()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("deadlock detected in re-entrant OnSave/OnDelete callbacks")
	}
}
