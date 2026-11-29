package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestSessionLifecycle(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	s := Session{ID: "s1", DriverID: "agy", NativeSessionID: "n1", Cwd: "/root", Title: "one"}
	if err := m.CreateSession(ctx, s); err != nil {
		t.Fatalf("CreateSession() error = %v", err)
	}
	if err := m.CreateSession(ctx, s); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate error = %v", err)
	}
	got, err := m.GetSession(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusIdle || got.CreatedAt.IsZero() {
		t.Errorf("defaults = %+v", got)
	}
	if _, err := m.GetSession(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing error = %v", err)
	}

	updated, err := m.UpdateSession(ctx, "s1", func(s *Session) error {
		s.Status = StatusRunning
		s.Title = "renamed"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status != StatusRunning || updated.Title != "renamed" {
		t.Errorf("updated = %+v", updated)
	}
	if _, err := m.UpdateSession(ctx, "missing", nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("update missing error = %v", err)
	}

	if err := m.CreateSession(ctx, Session{ID: "s2", DriverID: "agy"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	if _, err := m.UpdateSession(ctx, "s2", func(s *Session) error { s.Title = "newest"; return nil }); err != nil {
		t.Fatal(err)
	}
	list, err := m.ListSessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != "s2" {
		t.Errorf("list order = %+v", list)
	}
}

func TestEventsAndCoalescingBoundary(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	if err := m.CreateSession(ctx, Session{ID: "s1"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		ev, err := m.AppendEvent(ctx, "s1", "text_delta", json.RawMessage(`{"text":"x"}`))
		if err != nil {
			t.Fatal(err)
		}
		if ev.Seq != uint64(i+1) {
			t.Errorf("seq[%d] = %d", i, ev.Seq)
		}
	}
	if _, err := m.AppendEvent(ctx, "missing", "x", nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing append error = %v", err)
	}
	events, err := m.ListEvents(ctx, "s1", 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Seq != 2 || events[1].Seq != 3 {
		t.Errorf("events = %+v", events)
	}
	limited, err := m.ListEvents(ctx, "s1", 0, 1)
	if err != nil || len(limited) != 1 {
		t.Errorf("limited = %+v, err=%v", limited, err)
	}
	if _, err := m.ListEvents(ctx, "missing", 0, 10); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing list error = %v", err)
	}
}

func TestPermissions(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	if err := m.CreateSession(ctx, Session{ID: "s1"}); err != nil {
		t.Fatal(err)
	}
	p := Permission{ReqID: "p1", SessionID: "s1", RPCID: json.RawMessage(`"1"`), Title: "echo"}
	if err := m.CreatePermission(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := m.CreatePermission(ctx, p); !errors.Is(err, ErrExists) {
		t.Errorf("duplicate permission error = %v", err)
	}
	if n, _ := m.CountPending(ctx, "s1"); n != 1 {
		t.Errorf("pending = %d", n)
	}
	pending, err := m.ListPermissions(ctx, "s1", PermissionPending)
	if err != nil || len(pending) != 1 {
		t.Errorf("pending list = %+v err=%v", pending, err)
	}
	resolved, err := m.UpdatePermission(ctx, "p1", PermissionApproved, "allow")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Status != PermissionApproved || resolved.Decision != "allow" {
		t.Errorf("resolved = %+v", resolved)
	}
	if n, _ := m.CountPending(ctx, "s1"); n != 0 {
		t.Errorf("pending after decide = %d", n)
	}
	if _, err := m.UpdatePermission(ctx, "missing", "", ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing update error = %v", err)
	}
}

func TestDeleteCascades(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	if err := m.CreateSession(ctx, Session{ID: "s1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.AppendEvent(ctx, "s1", "text_delta", nil); err != nil {
		t.Fatal(err)
	}
	if err := m.CreatePermission(ctx, Permission{ReqID: "p1", SessionID: "s1"}); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteSession(ctx, "s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.GetPermission(ctx, "p1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("permission not deleted: %v", err)
	}
	if err := m.DeleteSession(ctx, "s1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("second delete error = %v", err)
	}
}

func TestCloneIsolation(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	raw := json.RawMessage(`{"a":1}`)
	if err := m.CreateSession(ctx, Session{ID: "s1", Config: raw}); err != nil {
		t.Fatal(err)
	}
	raw[0] = '['
	got, _ := m.GetSession(ctx, "s1")
	if got.Config[0] != '{' {
		t.Errorf("store shares caller buffer: %s", got.Config)
	}
}
