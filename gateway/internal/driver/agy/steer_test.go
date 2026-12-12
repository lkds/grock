package agy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"grock/gateway/internal/acp"
	"grock/gateway/internal/driver"
)

func eventText(ev driver.UnifiedEvent) string {
	if ev.Kind != driver.KindTextDelta {
		return ""
	}
	var p struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(ev.Payload, &p)
	return p.Text
}

func countKind(events []driver.UnifiedEvent, kind string) int {
	n := 0
	for _, ev := range events {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}

// TestSteerHandsOffActiveTurn mirrors the live `agy acp` behaviour: the first
// session/prompt resolves as soon as a second arrives, the second streams the
// steered output and emits the only final turn_done.
func TestSteerHandsOffActiveTurn(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	if _, err := d.NewSession(ctx, root, nil); err != nil {
		t.Fatal(err)
	}
	if !d.SupportsSteer() {
		t.Fatal("agy (NativeYOLO=false) must support steering")
	}

	releaseFirst := make(chan struct{})
	releaseSteer := make(chan struct{})
	firstStarted := make(chan struct{})
	steerEntered := make(chan struct{})
	var onceFirst, onceSteer sync.Once

	fake.mu.Lock()
	fake.promptBlock = nil
	fake.promptHook = func(ctx context.Context, idx int, params acp.PromptParams) (map[string]any, error) {
		switch idx {
		case 0:
			onceFirst.Do(func() { close(firstStarted) })
			<-releaseFirst
			// agy resolves the superseded prompt with a bare end_turn.
			return map[string]any{"stopReason": "end_turn"}, nil
		case 1:
			onceSteer.Do(func() { close(steerEntered) })
			// Steer owns the stream now: resolve prompt #1, then stream.
			close(releaseFirst)
			fake.triggerUpdate(acp.SessionUpdateNotification{
				SessionID: "native-1",
				Update:    json.RawMessage(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"steered output"}}`),
			})
			<-releaseSteer
			return map[string]any{"stopReason": "end_turn", "usage": map[string]any{"totalTokens": 5}}, nil
		default:
			return nil, fmt.Errorf("unexpected prompt call %d", idx)
		}
	}
	fake.mu.Unlock()

	var mu sync.Mutex
	var firstEvents, steerEvents []driver.UnifiedEvent
	firstErr := make(chan error, 1)
	go func() {
		firstErr <- d.Prompt(ctx, "native-1", root, driver.PromptInput{Text: "first"}, func(ev driver.UnifiedEvent) {
			mu.Lock()
			firstEvents = append(firstEvents, ev)
			mu.Unlock()
		})
	}()

	select {
	case <-firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("first prompt did not start")
	}

	steerErr := make(chan error, 1)
	go func() {
		steerErr <- d.Steer(ctx, "native-1", root, driver.PromptInput{Text: "steer"}, func(ev driver.UnifiedEvent) {
			mu.Lock()
			steerEvents = append(steerEvents, ev)
			mu.Unlock()
		})
	}()

	select {
	case <-steerEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("steer prompt did not start")
	}

	// The first Prompt must return ErrTurnSteered, without turn_done.
	select {
	case err := <-firstErr:
		if !errors.Is(err, driver.ErrTurnSteered) {
			t.Fatalf("first Prompt err = %v, want ErrTurnSteered", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first Prompt did not return after handoff")
	}
	mu.Lock()
	if countKind(firstEvents, driver.KindTurnDone) != 0 {
		t.Errorf("superseded turn emitted turn_done: %+v", firstEvents)
	}
	mu.Unlock()

	// Steer has not finished yet, so no turn_done may be emitted prematurely.
	mu.Lock()
	if countKind(steerEvents, driver.KindTurnDone) != 0 {
		t.Errorf("premature turn_done on steer: %+v", steerEvents)
	}
	mu.Unlock()

	close(releaseSteer)
	select {
	case err := <-steerErr:
		if err != nil {
			t.Fatalf("Steer err = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Steer did not return")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(steerEvents) == 0 || eventText(steerEvents[0]) != "steered output" {
		t.Fatalf("steer events = %+v", steerEvents)
	}
	if got := countKind(steerEvents, driver.KindTurnDone); got != 1 {
		t.Fatalf("steer turn_done count = %d (%+v)", got, steerEvents)
	}
}

// TestSteerChainedHandoff verifies a steer can itself be superseded by yet
// another steer, leaving exactly one owner and one final turn_done.
func TestSteerChainedHandoff(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	if _, err := d.NewSession(ctx, root, nil); err != nil {
		t.Fatal(err)
	}

	releaseFirst := make(chan struct{})
	releaseSteer1 := make(chan struct{})
	firstStarted := make(chan struct{})
	steer1Entered := make(chan struct{})
	steer2Entered := make(chan struct{})
	var onceFirst, onceS1, onceS2 sync.Once

	fake.mu.Lock()
	fake.promptBlock = nil
	fake.promptHook = func(ctx context.Context, idx int, params acp.PromptParams) (map[string]any, error) {
		switch idx {
		case 0:
			onceFirst.Do(func() { close(firstStarted) })
			<-releaseFirst
			return map[string]any{"stopReason": "end_turn"}, nil
		case 1:
			onceS1.Do(func() { close(steer1Entered) })
			close(releaseFirst)
			<-releaseSteer1
			return map[string]any{"stopReason": "end_turn"}, nil
		case 2:
			onceS2.Do(func() { close(steer2Entered) })
			close(releaseSteer1)
			fake.triggerUpdate(acp.SessionUpdateNotification{
				SessionID: "native-1",
				Update:    json.RawMessage(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"final"}}`),
			})
			return map[string]any{"stopReason": "end_turn", "usage": map[string]any{"totalTokens": 3}}, nil
		default:
			return nil, fmt.Errorf("unexpected prompt call %d", idx)
		}
	}
	fake.mu.Unlock()

	var mu sync.Mutex
	var e1, e2, e3 []driver.UnifiedEvent
	collect := func(dst *[]driver.UnifiedEvent) func(driver.UnifiedEvent) {
		return func(ev driver.UnifiedEvent) {
			mu.Lock()
			*dst = append(*dst, ev)
			mu.Unlock()
		}
	}
	errPrompt := make(chan error, 1)
	errS1 := make(chan error, 1)
	errS2 := make(chan error, 1)

	go func() { errPrompt <- d.Prompt(ctx, "native-1", root, driver.PromptInput{Text: "p"}, collect(&e1)) }()
	select {
	case <-firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("first prompt did not start")
	}
	go func() { errS1 <- d.Steer(ctx, "native-1", root, driver.PromptInput{Text: "s1"}, collect(&e2)) }()
	select {
	case <-steer1Entered:
	case <-time.After(3 * time.Second):
		t.Fatal("steer 1 did not start")
	}
	go func() { errS2 <- d.Steer(ctx, "native-1", root, driver.PromptInput{Text: "s2"}, collect(&e3)) }()
	select {
	case <-steer2Entered:
	case <-time.After(3 * time.Second):
		t.Fatal("steer 2 did not start")
	}

	if err := <-errPrompt; !errors.Is(err, driver.ErrTurnSteered) {
		t.Fatalf("Prompt err = %v, want ErrTurnSteered", err)
	}
	if err := <-errS1; !errors.Is(err, driver.ErrTurnSteered) {
		t.Fatalf("Steer 1 err = %v, want ErrTurnSteered", err)
	}
	if err := <-errS2; err != nil {
		t.Fatalf("Steer 2 err = %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if countKind(e1, driver.KindTurnDone) != 0 || countKind(e2, driver.KindTurnDone) != 0 {
		t.Fatalf("superseded turns emitted turn_done: e1=%+v e2=%+v", e1, e2)
	}
	if countKind(e3, driver.KindTurnDone) != 1 {
		t.Fatalf("final steer turn_done count = %d (%+v)", countKind(e3, driver.KindTurnDone), e3)
	}
	if len(e3) == 0 || eventText(e3[0]) != "final" {
		t.Fatalf("final steer events = %+v", e3)
	}
}

func TestSteerRequiresActiveTurnAndNativeMode(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	if _, err := d.NewSession(ctx, root, nil); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.promptBlock = nil
	fake.mu.Unlock()

	if err := d.Steer(ctx, "native-1", root, driver.PromptInput{Text: "idle"}, func(driver.UnifiedEvent) {}); !errors.Is(err, driver.ErrNoActiveTurn) {
		t.Fatalf("Steer with no active turn = %v, want ErrNoActiveTurn", err)
	}

	qd := New(Config{Bin: "qoder", NativeYOLO: true, AllowedRoot: root})
	qfake := newFakeACP()
	qd.newClient = func() (acpClient, error) { return qfake, nil }
	t.Cleanup(func() { _ = qd.Stop() })
	if qd.SupportsSteer() {
		t.Fatal("NativeYOLO driver must not advertise steering")
	}
	if err := qd.Steer(ctx, "native-1", root, driver.PromptInput{Text: "x"}, func(driver.UnifiedEvent) {}); !errors.Is(err, driver.ErrSteerUnsupported) {
		t.Fatalf("Steer on NativeYOLO = %v, want ErrSteerUnsupported", err)
	}
}
