package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func newSQLite(t *testing.T) *SQLite {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "grock.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestSQLitePRAGMASAndWAL(t *testing.T) {
	st := newSQLite(t)
	ctx := context.Background()
	var mode string
	if err := st.DB().QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
	var fk int
	if err := st.DB().QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
		t.Fatal(err)
	}
	if fk != 1 {
		t.Fatalf("foreign_keys = %d", fk)
	}
	var timeout int
	if err := st.DB().QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&timeout); err != nil {
		t.Fatal(err)
	}
	if timeout != 5000 {
		t.Fatalf("busy_timeout = %d", timeout)
	}
}

func TestSQLiteSessionLifecycle(t *testing.T) {
	st := newSQLite(t)
	ctx := context.Background()
	now := time.Now().UTC()
	sess := Session{
		ID: "s1", DriverID: "agy", NativeSessionID: "n1", Cwd: "/tmp", Title: "Hello",
		Status: StatusIdle, Config: json.RawMessage(`{"models":{"currentModelId":"m"}}`), CreatedAt: now, UpdatedAt: now,
	}
	if err := st.CreateSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSession(ctx, sess); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate create = %v", err)
	}
	got, err := st.GetSession(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "Hello" || string(got.Config) != `{"models":{"currentModelId":"m"}}` {
		t.Fatalf("session = %+v", got)
	}
	if _, err := st.GetSession(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing = %v", err)
	}
	updated, err := st.UpdateSession(ctx, "s1", func(s *Session) error {
		s.Status = StatusRunning
		s.Title = "Renamed"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status != StatusRunning || updated.Title != "Renamed" {
		t.Fatalf("updated = %+v", updated)
	}
	bound, err := st.UpdateNativeSessionID(ctx, "s1", "native-real")
	if err != nil {
		t.Fatal(err)
	}
	if bound.NativeSessionID != "native-real" {
		t.Fatalf("native = %q", bound.NativeSessionID)
	}
	list, err := st.ListSessions(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v err=%v", list, err)
	}
}

func TestSQLiteEventsSeqAndOrdering(t *testing.T) {
	st := newSQLite(t)
	ctx := context.Background()
	if err := st.CreateSession(ctx, Session{ID: "s1", DriverID: "agy", Cwd: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5; i++ {
		ev, err := st.AppendEvent(ctx, "s1", "text", json.RawMessage(`{"text":"x"}`))
		if err != nil {
			t.Fatal(err)
		}
		if ev.Seq != uint64(i) {
			t.Fatalf("seq = %d, want %d", ev.Seq, i)
		}
	}
	sess, _ := st.GetSession(ctx, "s1")
	if sess.LastSeq != 5 {
		t.Fatalf("last_seq = %d", sess.LastSeq)
	}
	events, err := st.ListEvents(ctx, "s1", 2, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Seq != 3 || events[1].Seq != 4 {
		t.Fatalf("events = %+v", events)
	}
	if _, err := st.AppendEvent(ctx, "missing", "text", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("append missing = %v", err)
	}
	if _, err := st.ListEvents(ctx, "missing", 0, 10); !errors.Is(err, ErrNotFound) {
		t.Fatalf("list missing = %v", err)
	}
}

func TestSQLiteConcurrentAppend(t *testing.T) {
	st := newSQLite(t)
	ctx := context.Background()
	if err := st.CreateSession(ctx, Session{ID: "s1", DriverID: "agy", Cwd: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	const n = 40
	var wg sync.WaitGroup
	errCh := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := st.AppendEvent(ctx, "s1", "text", json.RawMessage(`{"text":"x"}`)); err != nil {
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	events, err := st.ListEvents(ctx, "s1", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != n {
		t.Fatalf("events = %d, want %d", len(events), n)
	}
	for i, ev := range events {
		if ev.Seq != uint64(i+1) {
			t.Fatalf("gap at %d: %+v", i, ev)
		}
	}
}

func TestSQLitePermissionsAndExpiry(t *testing.T) {
	st := newSQLite(t)
	ctx := context.Background()
	if err := st.CreateSession(ctx, Session{ID: "s1", DriverID: "agy", Cwd: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	p := Permission{
		ReqID: "perm-1", SessionID: "s1", RPCID: json.RawMessage(`"1"`), Title: "run",
		Tool: json.RawMessage(`{"name":"run_command"}`), Options: json.RawMessage(`[{"optionId":"allow"}]`),
		Status: PermissionPending, CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(-time.Second),
	}
	if err := st.CreatePermission(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := st.CreatePermission(ctx, p); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate = %v", err)
	}
	n, err := st.CountPending(ctx, "s1")
	if err != nil || n != 1 {
		t.Fatalf("count = %d err=%v", n, err)
	}
	expired, err := st.ExpirePendingPermissions(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(expired) != 1 || expired[0].Status != PermissionExpired {
		t.Fatalf("expired = %+v", expired)
	}
	got, _ := st.GetPermission(ctx, "perm-1")
	if got.Status != PermissionExpired || got.Decision != "timeout" {
		t.Fatalf("perm = %+v", got)
	}
	// A second scan must not report it again.
	again, err := st.ExpirePendingPermissions(ctx, now)
	if err != nil || len(again) != 0 {
		t.Fatalf("second scan = %+v err=%v", again, err)
	}
}

func TestSQLitePermissionUpdateAndFilters(t *testing.T) {
	st := newSQLite(t)
	ctx := context.Background()
	for _, id := range []string{"s1", "s2"} {
		if err := st.CreateSession(ctx, Session{ID: id, DriverID: "agy", Cwd: "/tmp"}); err != nil {
			t.Fatal(err)
		}
	}
	_ = st.CreatePermission(ctx, Permission{ReqID: "p1", SessionID: "s1", Status: PermissionPending})
	_ = st.CreatePermission(ctx, Permission{ReqID: "p2", SessionID: "s2", Status: PermissionPending})
	p, err := st.UpdatePermission(ctx, "p1", PermissionApproved, "allow")
	if err != nil || p.Status != PermissionApproved {
		t.Fatalf("update = %+v err=%v", p, err)
	}
	if _, err := st.UpdatePermission(ctx, "nope", PermissionDenied, "deny"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing update = %v", err)
	}
	all, _ := st.ListPermissions(ctx, "", PermissionPending)
	if len(all) != 1 || all[0].ReqID != "p2" {
		t.Fatalf("pending = %+v", all)
	}
	s1, _ := st.ListPermissions(ctx, "s1", "")
	if len(s1) != 1 || s1[0].ReqID != "p1" {
		t.Fatalf("s1 = %+v", s1)
	}
}

func TestSQLiteSettingsAndAudit(t *testing.T) {
	st := newSQLite(t)
	ctx := context.Background()
	if _, err := st.GetSetting(ctx, "push_settings"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing setting = %v", err)
	}
	if err := st.SetSetting(ctx, "push_settings", `{"enabled":true}`); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(ctx, "push_settings", `{"enabled":false}`); err != nil {
		t.Fatal(err)
	}
	v, err := st.GetSetting(ctx, "push_settings")
	if err != nil || v != `{"enabled":false}` {
		t.Fatalf("setting = %q err=%v", v, err)
	}
	a, err := st.AppendAuditLog(ctx, AuditLog{SessionID: "s1", Action: "permission_created", Detail: json.RawMessage(`{"reqId":"p1"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if a.ID == 0 {
		t.Fatal("audit id not assigned")
	}
	list, err := st.ListAuditLogs(ctx, "", 10)
	if err != nil || len(list) != 1 {
		t.Fatalf("audit list = %+v err=%v", list, err)
	}
	other, _ := st.ListAuditLogs(ctx, "other", 10)
	if len(other) != 0 {
		t.Fatalf("filtered audit = %+v", other)
	}
}

func TestSQLiteDeleteCascades(t *testing.T) {
	st := newSQLite(t)
	ctx := context.Background()
	if err := st.CreateSession(ctx, Session{ID: "s1", DriverID: "agy", Cwd: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	_, _ = st.AppendEvent(ctx, "s1", "text", json.RawMessage(`{"text":"x"}`))
	_ = st.CreatePermission(ctx, Permission{ReqID: "p1", SessionID: "s1", Status: PermissionPending})
	if err := st.DeleteSession(ctx, "s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetSession(ctx, "s1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("session still present: %v", err)
	}
	if _, err := st.GetPermission(ctx, "p1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("permission still present: %v", err)
	}
	if err := st.DeleteSession(ctx, "s1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete = %v", err)
	}
}

func TestSQLiteReopenPersists(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "grock.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := st.CreateSession(ctx, Session{ID: "s1", DriverID: "codex", Cwd: "/tmp", Title: "T"}); err != nil {
		t.Fatal(err)
	}
	_, _ = st.AppendEvent(ctx, "s1", "user_msg", json.RawMessage(`{"text":"hi"}`))
	_ = st.Close()

	st2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	sess, err := st2.GetSession(ctx, "s1")
	if err != nil || sess.Title != "T" || sess.LastSeq != 1 {
		t.Fatalf("reopen session = %+v err=%v", sess, err)
	}
}
