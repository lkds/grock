package permission

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/store"
)

type fakeDriver struct {
	mu       sync.Mutex
	responds []string
}

func (f *fakeDriver) Info() driver.DriverInfo     { return driver.DriverInfo{ID: "fake", Name: "Fake"} }
func (f *fakeDriver) Start(context.Context) error { return nil }
func (f *fakeDriver) Stop() error                 { return nil }
func (f *fakeDriver) NewSession(context.Context, string, map[string]any) (*driver.SessionInitResult, error) {
	return &driver.SessionInitResult{NativeSessionID: "n1"}, nil
}
func (f *fakeDriver) LoadSession(context.Context, string, string) (*driver.SessionInitResult, error) {
	return &driver.SessionInitResult{NativeSessionID: "n1"}, nil
}
func (f *fakeDriver) Prompt(context.Context, string, string, driver.PromptInput, func(driver.UnifiedEvent)) error {
	return nil
}
func (f *fakeDriver) Cancel(context.Context, string) error { return nil }
func (f *fakeDriver) SetConfigOption(context.Context, string, string, string) (json.RawMessage, error) {
	return nil, driver.ErrUnsupported
}
func (f *fakeDriver) RespondPermission(_ context.Context, _ string, rpcID json.RawMessage, optionID string, cancelled bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.responds = append(f.responds, string(rpcID)+"|"+optionID+"|"+boolString(cancelled))
	return nil
}
func boolString(b bool) string {
	if b {
		return "cancelled"
	}
	return "selected"
}

func TestPushConfigDefaultsAndValidation(t *testing.T) {
	st := store.NewMemory()
	n := NewNotifier(st, nil, log.New(io.Discard, "", 0))
	cfg, err := n.LoadPushConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Enabled || !cfg.NotifyOnPermission || !cfg.NotifyOnTurnDone || cfg.DelaySeconds != DefaultDelaySeconds {
		t.Fatalf("defaults = %+v", cfg)
	}
	if _, err := n.SavePushConfig(context.Background(), PushConfig{Enabled: true, BarkURL: "not-a-url"}); err == nil {
		t.Fatal("expected invalid URL error")
	}
	saved, err := n.SavePushConfig(context.Background(), PushConfig{Enabled: true, WebhookURL: "https://example.com/hook"})
	if err != nil {
		t.Fatal(err)
	}
	if saved.DelaySeconds != DefaultDelaySeconds {
		t.Fatalf("delay = %d", saved.DelaySeconds)
	}
}

func TestNotifierSendsAllChannels(t *testing.T) {
	var (
		mu      sync.Mutex
		gotBark bool
		gotNtfy string
		gotHook webhookPayload
	)
	bark := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotBark = true
		mu.Unlock()
		w.WriteHeader(200)
	}))
	defer bark.Close()
	ntfy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotNtfy = string(body)
		mu.Unlock()
		w.WriteHeader(200)
	}))
	defer ntfy.Close()
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotHook)
		w.WriteHeader(200)
	}))
	defer hook.Close()

	st := store.NewMemory()
	n := NewNotifier(st, nil, log.New(io.Discard, "", 0))
	if _, err := n.SavePushConfig(context.Background(), PushConfig{
		Enabled: true, BarkURL: bark.URL, NtfyURL: ntfy.URL, WebhookURL: hook.URL,
	}); err != nil {
		t.Fatal(err)
	}
	sent, err := n.Send(context.Background(), Notification{
		Event: "permission_request", SessionID: "s1", ReqID: "p1", Title: "Approve", Body: "run ls",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(sent, ",") != "bark,ntfy,webhook" {
		t.Fatalf("sent = %v", sent)
	}
	mu.Lock()
	defer mu.Unlock()
	if !gotBark {
		t.Error("bark not called")
	}
	if gotNtfy != "run ls" {
		t.Errorf("ntfy body = %q", gotNtfy)
	}
	if gotHook.Event != "permission_request" || gotHook.SessionID != "s1" || gotHook.ReqID != "p1" || gotHook.Title != "Approve" {
		t.Errorf("webhook = %+v", gotHook)
	}
	if gotHook.Timestamp == "" {
		t.Error("webhook timestamp missing")
	}
}

func TestNotifierDisabledAndNoChannel(t *testing.T) {
	st := store.NewMemory()
	n := NewNotifier(st, nil, log.New(io.Discard, "", 0))
	sent, err := n.Send(context.Background(), Notification{Event: "x"})
	if err != nil || sent != nil {
		t.Fatalf("disabled send = %v %v", sent, err)
	}
	if _, err := n.SavePushConfig(context.Background(), PushConfig{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Send(context.Background(), Notification{Event: "x"}); err == nil {
		t.Fatal("expected no-channel error")
	}
}

func TestHubExpiresOverduePermission(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	if err := st.CreateSession(ctx, store.Session{ID: "s1", DriverID: "fake", NativeSessionID: "n1", Cwd: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	drv := &fakeDriver{}
	reg := driver.NewRegistry()
	if err := reg.Register(drv); err != nil {
		t.Fatal(err)
	}
	if err := st.CreatePermission(ctx, store.Permission{
		ReqID: "p1", SessionID: "s1", RPCID: json.RawMessage(`"7"`), Title: "run",
		Status: store.PermissionPending, CreatedAt: time.Now().Add(-time.Minute), ExpiresAt: time.Now().Add(-time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreatePermission(ctx, store.Permission{
		ReqID: "p2", SessionID: "s1", RPCID: json.RawMessage(`"8"`), Title: "later",
		Status: store.PermissionPending, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	expiredCh := make(chan store.Permission, 1)
	h := NewHub(Config{
		Store: st, Registry: reg, Logger: log.New(io.Discard, "", 0),
		OnExpired: func(p store.Permission) { expiredCh <- p },
	})
	if err := h.ScanOnce(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-expiredCh:
		if p.ReqID != "p1" || p.Status != store.PermissionExpired {
			t.Fatalf("expired = %+v", p)
		}
	default:
		t.Fatal("OnExpired not called")
	}
	drv.mu.Lock()
	if len(drv.responds) != 1 || !strings.Contains(drv.responds[0], "cancelled") {
		t.Fatalf("responds = %v", drv.responds)
	}
	drv.mu.Unlock()
	got, _ := st.GetPermission(ctx, "p1")
	if got.Status != store.PermissionExpired || got.Decision != "timeout" {
		t.Fatalf("p1 = %+v", got)
	}
	p2, _ := st.GetPermission(ctx, "p2")
	if p2.Status != store.PermissionPending {
		t.Fatalf("p2 = %+v", p2)
	}
	logs, _ := st.ListAuditLogs(ctx, "s1", 10)
	if len(logs) != 1 || logs[0].Action != "permission_expired" {
		t.Fatalf("audit = %+v", logs)
	}
}

func TestHubUsesCustomExpireFunc(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	_ = st.CreateSession(ctx, store.Session{ID: "s1", DriverID: "fake", NativeSessionID: "n1", Cwd: "/tmp"})
	_ = st.CreatePermission(ctx, store.Permission{
		ReqID: "p1", SessionID: "s1", Status: store.PermissionPending,
		CreatedAt: time.Now().Add(-time.Minute), ExpiresAt: time.Now().Add(-time.Second),
	})
	called := 0
	h := NewHub(Config{Store: st, Logger: log.New(io.Discard, "", 0), ExpireFunc: func(_ context.Context, p store.Permission) (store.Permission, bool, error) {
		called++
		updated, err := st.UpdatePermission(context.Background(), p.ReqID, store.PermissionExpired, "custom")
		return updated, true, err
	}})
	if err := h.ScanOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if called != 1 {
		t.Fatalf("expire func calls = %d", called)
	}
	got, _ := st.GetPermission(ctx, "p1")
	if got.Decision != "custom" {
		t.Fatalf("permission = %+v", got)
	}
}

func TestHubStartStopIdempotent(t *testing.T) {
	st := store.NewMemory()
	h := NewHub(Config{Store: st, Interval: 5 * time.Millisecond, Logger: log.New(io.Discard, "", 0)})
	h.Start()
	h.Start()
	h.Stop()
	h.Stop()
}

func TestHubExpiresAllOverduePermissions(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	_ = st.CreateSession(ctx, store.Session{ID: "s1", DriverID: "fake", NativeSessionID: "n1", Cwd: "/tmp"})
	drv := &fakeDriver{}
	reg := driver.NewRegistry()
	_ = reg.Register(drv)
	for _, id := range []string{"a", "b", "c"} {
		_ = st.CreatePermission(ctx, store.Permission{
			ReqID: id, SessionID: "s1", RPCID: json.RawMessage(`"1"`), Status: store.PermissionPending,
			CreatedAt: time.Now().Add(-time.Minute), ExpiresAt: time.Now().Add(-time.Second),
		})
	}
	count := 0
	h := NewHub(Config{Store: st, Registry: reg, Logger: log.New(io.Discard, "", 0), OnExpired: func(store.Permission) { count++ }})
	if err := h.ScanOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if count != 3 {
		t.Fatalf("OnExpired calls = %d", count)
	}
	drv.mu.Lock()
	responses := len(drv.responds)
	drv.mu.Unlock()
	if responses != 3 {
		t.Fatalf("driver responses = %d", responses)
	}
	logs, _ := st.ListAuditLogs(ctx, "s1", 10)
	if len(logs) != 3 {
		t.Fatalf("audit logs = %d", len(logs))
	}
}
