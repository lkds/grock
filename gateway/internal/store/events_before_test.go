package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func seedEvents(t *testing.T, st Store, n int) {
	t.Helper()
	ctx := context.Background()
	if err := st.CreateSession(ctx, Session{ID: "s1", DriverID: "agy", Cwd: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if _, err := st.AppendEvent(ctx, "s1", "text", json.RawMessage(`{"text":"x"}`)); err != nil {
			t.Fatal(err)
		}
	}
}

func assertSeqs(t *testing.T, events []Event, want ...uint64) {
	t.Helper()
	if len(events) != len(want) {
		t.Fatalf("events = %+v, want seqs %v", events, want)
	}
	for i, seq := range want {
		if events[i].Seq != seq {
			t.Fatalf("event[%d].seq = %d, want %d (%+v)", i, events[i].Seq, seq, events)
		}
	}
}

func testListEventsBefore(t *testing.T, st Store) {
	ctx := context.Background()
	seedEvents(t, st, 10)

	events, hasMore, err := st.ListEventsBefore(ctx, "s1", 0, 3)
	if err != nil {
		t.Fatal(err)
	}
	assertSeqs(t, events, 8, 9, 10)
	if !hasMore {
		t.Fatal("tail window should report hasMore")
	}

	events, hasMore, err = st.ListEventsBefore(ctx, "s1", 8, 3)
	if err != nil {
		t.Fatal(err)
	}
	assertSeqs(t, events, 5, 6, 7)
	if !hasMore {
		t.Fatal("middle window should report hasMore")
	}

	events, hasMore, err = st.ListEventsBefore(ctx, "s1", 3, 3)
	if err != nil {
		t.Fatal(err)
	}
	assertSeqs(t, events, 1, 2)
	if hasMore {
		t.Fatal("first window must not report hasMore")
	}

	events, hasMore, err = st.ListEventsBefore(ctx, "s1", 1, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 || hasMore {
		t.Fatalf("before first = %+v hasMore=%t", events, hasMore)
	}

	if _, _, err := st.ListEventsBefore(ctx, "missing", 0, 3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing session error = %v", err)
	}
}

func TestMemoryListEventsBefore(t *testing.T) {
	testListEventsBefore(t, NewMemory())
}

func TestSQLiteListEventsBefore(t *testing.T) {
	testListEventsBefore(t, newSQLite(t))
}
