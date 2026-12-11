package server

import (
	"context"
	"encoding/json"
	"testing"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/store"
)

type unsolicitedDriver struct {
	*fakeDriver
	onUnsolicited func(nativeSessionID string, ev driver.UnifiedEvent)
}

func (u *unsolicitedDriver) SetUnsolicitedEventHandler(fn func(nativeSessionID string, ev driver.UnifiedEvent)) {
	u.onUnsolicited = fn
}

func TestUnsolicitedEventsPersistedForIdleSession(t *testing.T) {
	root := t.TempDir()
	base := newFakeDriver("agy", root)
	drv := &unsolicitedDriver{fakeDriver: base}
	reg := driver.NewRegistry()
	reg.MustRegister(drv)

	st := store.NewMemory()
	srv := New(Config{
		AllowedRoot: root,
		Registry:    reg,
		Store:       st,
	})

	sess := store.Session{
		ID:              "s_bg_1",
		DriverID:        "fake",
		NativeSessionID: "native-bg-1",
		Cwd:             srv.cfg.AllowedRoot,
		Title:           "bg-test",
		Status:          store.StatusIdle,
	}
	if err := st.CreateSession(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
	if drv.onUnsolicited == nil {
		t.Fatal("expected server.New to register unsolicited event handler")
	}

	drv.onUnsolicited("native-bg-1", driver.Event(driver.KindTextDelta, map[string]string{"text": "cron wakeup"}))
	srv.flushSession(sess.ID)
	drv.onUnsolicited("native-bg-1", driver.Event(driver.KindTurnDone, map[string]string{"stopReason": "end_turn"}))

	events, err := st.ListEvents(context.Background(), sess.ID, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) < 2 {
		t.Fatalf("expected >=2 persisted events, got %d: %+v", len(events), events)
	}
	var payload struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(events[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if events[0].Kind != "text" || payload.Text != "cron wakeup" {
		t.Fatalf("first event = (%s, %q), want (text, cron wakeup)", events[0].Kind, payload.Text)
	}
}
