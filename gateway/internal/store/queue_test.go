package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// queueStores returns both Store implementations so every queue contract test
// runs against the in-memory and the SQLite backends.
func queueStores(t *testing.T) map[string]Store {
	t.Helper()
	ctx := context.Background()

	mem := NewMemory()
	if err := mem.CreateSession(ctx, Session{ID: "s1", DriverID: "agy", Cwd: "/tmp"}); err != nil {
		t.Fatal(err)
	}

	sql, err := Open(filepath.Join(t.TempDir(), "grock.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sql.Close() })
	if err := sql.CreateSession(ctx, Session{ID: "s1", DriverID: "agy", Cwd: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	return map[string]Store{"memory": mem, "sqlite": sql}
}

func TestQueueFIFOAndPopNext(t *testing.T) {
	ctx := context.Background()
	for name, st := range queueStores(t) {
		t.Run(name, func(t *testing.T) {
			for _, text := range []string{"first", "second", "third"} {
				item, err := st.EnqueueMessage(ctx, QueuedMessage{SessionID: "s1", Text: text, Attachments: json.RawMessage(`[]`)})
				if err != nil {
					t.Fatalf("enqueue %s: %v", text, err)
				}
				if item.ID == "" {
					t.Fatal("enqueue did not assign an id")
				}
				if item.CreatedAt.IsZero() {
					t.Error("enqueue did not set created_at")
				}
			}
			items, err := st.ListQueuedMessages(ctx, "s1")
			if err != nil {
				t.Fatal(err)
			}
			if len(items) != 3 || items[0].Text != "first" || items[1].Text != "second" || items[2].Text != "third" {
				t.Fatalf("fifo order = %+v", items)
			}

			popped, ok, err := st.PopNextQueuedMessage(ctx, "s1")
			if err != nil || !ok || popped.Text != "first" {
				t.Fatalf("pop next = %+v ok=%v err=%v", popped, ok, err)
			}
			items, _ = st.ListQueuedMessages(ctx, "s1")
			if len(items) != 2 || items[0].Text != "second" {
				t.Fatalf("after pop = %+v", items)
			}

			// Empty queue yields a zero value, false, nil.
			_, _, _ = st.PopNextQueuedMessage(ctx, "s1")
			_, _, _ = st.PopNextQueuedMessage(ctx, "s1")
			zero, ok, err := st.PopNextQueuedMessage(ctx, "s1")
			if err != nil || ok || zero.Text != "" {
				t.Fatalf("empty pop = %+v ok=%v err=%v", zero, ok, err)
			}
			items, err = st.ListQueuedMessages(ctx, "s1")
			if err != nil {
				t.Fatal(err)
			}
			if items == nil || len(items) != 0 {
				t.Fatalf("empty list must be non-nil: %#v", items)
			}
		})
	}
}

func TestQueueUpdateDeleteAndPopByID(t *testing.T) {
	ctx := context.Background()
	for name, st := range queueStores(t) {
		t.Run(name, func(t *testing.T) {
			a, err := st.EnqueueMessage(ctx, QueuedMessage{SessionID: "s1", Text: "alpha"})
			if err != nil {
				t.Fatal(err)
			}
			b, err := st.EnqueueMessage(ctx, QueuedMessage{SessionID: "s1", Text: "beta"})
			if err != nil {
				t.Fatal(err)
			}

			updated, err := st.UpdateQueuedMessage(ctx, "s1", a.ID, "alpha edited")
			if err != nil {
				t.Fatalf("update: %v", err)
			}
			if updated.Text != "alpha edited" || !updated.UpdatedAt.After(updated.CreatedAt) && !updated.UpdatedAt.Equal(updated.CreatedAt) {
				t.Fatalf("updated = %+v", updated)
			}
			if _, err := st.UpdateQueuedMessage(ctx, "s1", "missing", "x"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("update missing = %v", err)
			}

			popped, ok, err := st.PopQueuedMessageByID(ctx, "s1", b.ID)
			if err != nil || !ok || popped.Text != "beta" {
				t.Fatalf("pop by id = %+v ok=%v err=%v", popped, ok, err)
			}
			if _, ok, _ := st.PopQueuedMessageByID(ctx, "s1", b.ID); ok {
				t.Fatal("popping the same id twice should be false")
			}
			if _, ok, _ := st.PopQueuedMessageByID(ctx, "s1", "missing"); ok {
				t.Fatal("pop by missing id should be false")
			}

			if err := st.DeleteQueuedMessage(ctx, "s1", a.ID); err != nil {
				t.Fatalf("delete: %v", err)
			}
			if err := st.DeleteQueuedMessage(ctx, "s1", a.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("delete missing = %v", err)
			}
			items, err := st.ListQueuedMessages(ctx, "s1")
			if err != nil {
				t.Fatal(err)
			}
			if items == nil || len(items) != 0 {
				t.Fatalf("after delete = %#v", items)
			}
		})
	}
}

func TestQueueCascadeDeleteWithSession(t *testing.T) {
	ctx := context.Background()
	for name, st := range queueStores(t) {
		t.Run(name, func(t *testing.T) {
			if _, err := st.EnqueueMessage(ctx, QueuedMessage{SessionID: "s1", Text: "queued"}); err != nil {
				t.Fatal(err)
			}
			if err := st.DeleteSession(ctx, "s1"); err != nil {
				t.Fatal(err)
			}
			items, err := st.ListQueuedMessages(ctx, "s1")
			if err != nil {
				t.Fatal(err)
			}
			if len(items) != 0 {
				t.Fatalf("queued rows survived session delete: %+v", items)
			}
		})
	}
}

func TestQueueIsolationBetweenSessions(t *testing.T) {
	ctx := context.Background()
	for name, st := range queueStores(t) {
		t.Run(name, func(t *testing.T) {
			if err := st.CreateSession(ctx, Session{ID: "s2", DriverID: "agy", Cwd: "/tmp2"}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.EnqueueMessage(ctx, QueuedMessage{SessionID: "s1", Text: "one"}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.EnqueueMessage(ctx, QueuedMessage{SessionID: "s2", Text: "two"}); err != nil {
				t.Fatal(err)
			}
			one, err := st.ListQueuedMessages(ctx, "s1")
			if err != nil {
				t.Fatal(err)
			}
			two, err := st.ListQueuedMessages(ctx, "s2")
			if err != nil {
				t.Fatal(err)
			}
			if len(one) != 1 || one[0].Text != "one" || len(two) != 1 || two[0].Text != "two" {
				t.Fatalf("isolation s1=%+v s2=%+v", one, two)
			}
			// Pop is scoped to the session id.
			if _, ok, _ := st.PopQueuedMessageByID(ctx, "s2", one[0].ID); ok {
				t.Fatal("pop by id must not cross sessions")
			}
			// Keep timestamps meaningful.
			if !one[0].UpdatedAt.Equal(one[0].CreatedAt) && one[0].UpdatedAt.Before(one[0].CreatedAt) {
				t.Fatalf("timestamps = %+v", one[0])
			}
			_ = time.Now()
		})
	}
}
