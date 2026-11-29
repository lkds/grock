package store

import (
	"context"
	"encoding/json"
	"testing"
)

func TestListUsageEventsBothStores(t *testing.T) {
	ctx := context.Background()
	stores := map[string]func(t *testing.T) Store{
		"memory": func(t *testing.T) Store { return NewMemory() },
		"sqlite": func(t *testing.T) Store { return newSQLite(t) },
	}
	for name, factory := range stores {
		t.Run(name, func(t *testing.T) {
			st := factory(t)
			for _, sess := range []Session{
				{ID: "s1", DriverID: "agy", Title: "Gemini chat"},
				{ID: "s2", DriverID: "codex", Title: "Codex chat"},
			} {
				if err := st.CreateSession(ctx, sess); err != nil {
					t.Fatal(err)
				}
			}
			// Non-terminal events must never appear in usage rows.
			if _, err := st.AppendEvent(ctx, "s1", "text_delta", json.RawMessage(`{"text":"hi"}`)); err != nil {
				t.Fatal(err)
			}
			payloads := []struct {
				session, kind, body string
			}{
				{"s1", "turn_done", `{"usage":{"input_tokens":5,"output_tokens":7}}`},
				{"s1", "turn_done", `{"usage":{"totalTokens":20}}`},
				{"s2", "turn_done", `{"stopReason":"end_turn"}`},
			}
			for _, p := range payloads {
				if _, err := st.AppendEvent(ctx, p.session, p.kind, json.RawMessage(p.body)); err != nil {
					t.Fatal(err)
				}
			}
			rows, err := st.ListUsageEvents(ctx)
			if err != nil {
				t.Fatalf("ListUsageEvents: %v", err)
			}
			if len(rows) != 3 {
				t.Fatalf("rows = %d, want 3: %+v", len(rows), rows)
			}
			if rows[0].SessionID != "s1" || rows[0].DriverID != "agy" || rows[0].Title != "Gemini chat" {
				t.Fatalf("row0 = %+v", rows[0])
			}
			if rows[0].Kind != "turn_done" || rows[0].Seq != 2 {
				t.Fatalf("row0 event = %+v", rows[0])
			}
			if string(rows[0].Payload) != `{"usage":{"input_tokens":5,"output_tokens":7}}` {
				t.Fatalf("row0 payload = %s", rows[0].Payload)
			}
			if rows[2].SessionID != "s2" || rows[2].DriverID != "codex" || rows[2].Title != "Codex chat" {
				t.Fatalf("row2 = %+v", rows[2])
			}
			if rows[0].SessionCount != 1 || rows[2].SessionCount != 1 {
				t.Fatalf("session counts = %d/%d", rows[0].SessionCount, rows[2].SessionCount)
			}

			// A second AGY session raises that driver's count for every row.
			if err := st.CreateSession(ctx, Session{ID: "s3", DriverID: "agy", Title: "Second"}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.AppendEvent(ctx, "s3", "turn_done", json.RawMessage(`{}`)); err != nil {
				t.Fatal(err)
			}
			rows, err = st.ListUsageEvents(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 4 {
				t.Fatalf("rows after s3 = %d", len(rows))
			}
			for _, row := range rows {
				want := 1
				if row.DriverID == "agy" {
					want = 2
				}
				if row.SessionCount != want {
					t.Fatalf("%s %s sessionCount = %d, want %d", row.DriverID, row.SessionID, row.SessionCount, want)
				}
			}
		})
	}
}
