// Package permission implements the gateway's approval centre: pending
// permission expiry, audit logging and out-of-band push notifications.
package permission

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"grock/gateway/internal/store"
)

// PushSettingsKey is the kv_settings key holding the push configuration.
const PushSettingsKey = "push_settings"

// DefaultDelaySeconds is how long an online approval may stay unanswered
// before a push notification is sent as a fallback.
const DefaultDelaySeconds = 15

// PushConfig is hot-reloadable and stored as JSON in kv_settings.
type PushConfig struct {
	Enabled            bool   `json:"enabled"`
	BarkURL            string `json:"barkUrl"`
	NtfyURL            string `json:"ntfyUrl"`
	WebhookURL         string `json:"webhookUrl"`
	NotifyOnPermission bool   `json:"notifyOnPermission"`
	NotifyOnTurnDone   bool   `json:"notifyOnTurnDone"`
	DelaySeconds       int    `json:"delaySeconds"`
}

// DefaultPushConfig returns the defaults applied when no settings are stored.
func DefaultPushConfig() PushConfig {
	return PushConfig{
		Enabled:            false,
		NotifyOnPermission: true,
		NotifyOnTurnDone:   true,
		DelaySeconds:       DefaultDelaySeconds,
	}
}

// Normalize fills defaults for omitted fields.
func (c PushConfig) Normalize() PushConfig {
	if c.DelaySeconds <= 0 {
		c.DelaySeconds = DefaultDelaySeconds
	}
	return c
}

// Notification is one out-of-band push event.
type Notification struct {
	Event     string    `json:"event"`
	SessionID string    `json:"sessionId"`
	ReqID     string    `json:"reqId"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	Timestamp time.Time `json:"timestamp"`
}

type webhookPayload struct {
	Event     string `json:"event"`
	SessionID string `json:"sessionId"`
	ReqID     string `json:"reqId"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	Timestamp string `json:"timestamp"`
}

// Notifier delivers push notifications through Bark, ntfy and/or a generic
// JSON webhook. Configuration is read from the store on every send so changes
// made via PUT /api/settings/push take effect immediately.
type Notifier struct {
	store  store.Store
	client *http.Client
	log    *log.Logger
}

// NewNotifier returns a notifier. A nil HTTP client uses a 10s timeout.
func NewNotifier(st store.Store, client *http.Client, logger *log.Logger) *Notifier {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	return &Notifier{store: st, client: client, log: logger}
}

// LoadPushConfig returns stored settings or defaults when none exist.
func (n *Notifier) LoadPushConfig(ctx context.Context) (PushConfig, error) {
	cfg := DefaultPushConfig()
	raw, err := n.store.GetSetting(ctx, PushSettingsKey)
	if errors.Is(err, store.ErrNotFound) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if strings.TrimSpace(raw) == "" {
		return cfg, nil
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return DefaultPushConfig(), fmt.Errorf("permission: decode push settings: %w", err)
	}
	return cfg.Normalize(), nil
}

// SavePushConfig validates and persists push settings.
func (n *Notifier) SavePushConfig(ctx context.Context, cfg PushConfig) (PushConfig, error) {
	cfg = cfg.Normalize()
	for name, rawURL := range map[string]string{"barkUrl": cfg.BarkURL, "ntfyUrl": cfg.NtfyURL, "webhookUrl": cfg.WebhookURL} {
		if strings.TrimSpace(rawURL) == "" {
			continue
		}
		u, err := url.Parse(rawURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return PushConfig{}, fmt.Errorf("permission: invalid %s %q", name, rawURL)
		}
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return PushConfig{}, err
	}
	if err := n.store.SetSetting(ctx, PushSettingsKey, string(raw)); err != nil {
		return PushConfig{}, err
	}
	return cfg, nil
}

// Send delivers a notification to every configured channel. It returns the
// channel names that accepted the message and a joined error for failures.
func (n *Notifier) Send(ctx context.Context, ev Notification) ([]string, error) {
	cfg, err := n.LoadPushConfig(ctx)
	if err != nil {
		return nil, err
	}
	if !cfg.Enabled {
		return nil, nil
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	var (
		sent []string
		errs []error
	)
	if strings.TrimSpace(cfg.BarkURL) != "" {
		if err := n.sendBark(ctx, cfg.BarkURL, ev); err != nil {
			errs = append(errs, fmt.Errorf("bark: %w", err))
		} else {
			sent = append(sent, "bark")
		}
	}
	if strings.TrimSpace(cfg.NtfyURL) != "" {
		if err := n.sendNtfy(ctx, cfg.NtfyURL, ev); err != nil {
			errs = append(errs, fmt.Errorf("ntfy: %w", err))
		} else {
			sent = append(sent, "ntfy")
		}
	}
	if strings.TrimSpace(cfg.WebhookURL) != "" {
		if err := n.sendWebhook(ctx, cfg.WebhookURL, ev); err != nil {
			errs = append(errs, fmt.Errorf("webhook: %w", err))
		} else {
			sent = append(sent, "webhook")
		}
	}
	if len(sent) == 0 && len(errs) == 0 {
		return nil, errors.New("permission: no push channel configured")
	}
	return sent, errors.Join(errs...)
}

// Test sends a synthetic notification through all configured channels.
func (n *Notifier) Test(ctx context.Context) ([]string, error) {
	return n.Send(ctx, Notification{
		Event: "test",
		Title: "Grock 测试推送",
		Body:  "如果你看到这条消息，说明推送通道配置成功。",
	})
}

func (n *Notifier) sendBark(ctx context.Context, endpoint string, ev Notification) error {
	payload, _ := json.Marshal(map[string]any{
		"title": ev.Title,
		"body":  ev.Body,
		"group": "Grock",
		"sound": "bell",
	})
	status, body, err := n.do(ctx, http.MethodPost, endpoint, "application/json", payload)
	if err == nil && status >= 200 && status < 300 {
		return nil
	}
	// Bark also supports a plain GET form: <base>/<title>/<body>.
	fallback := strings.TrimRight(endpoint, "/") + "/" + url.PathEscape(ev.Title) + "/" + url.PathEscape(ev.Body)
	gstatus, gbody, gerr := n.do(ctx, http.MethodGet, fallback, "", nil)
	if gerr == nil && gstatus >= 200 && gstatus < 300 {
		return nil
	}
	if err != nil {
		return err
	}
	if gerr != nil {
		return gerr
	}
	return fmt.Errorf("bark status %d: %s (get status %d: %s)", status, truncate(body), gstatus, truncate(gbody))
}

func (n *Notifier) sendNtfy(ctx context.Context, endpoint string, ev Notification) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader([]byte(ev.Body)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	req.Header.Set("Title", ev.Title)
	req.Header.Set("Priority", "high")
	req.Header.Set("Tags", "warning")
	resp, err := n.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("ntfy status %d: %s", resp.StatusCode, truncate(string(body)))
	}
	return nil
}

func (n *Notifier) sendWebhook(ctx context.Context, endpoint string, ev Notification) error {
	payload, err := json.Marshal(webhookPayload{
		Event:     ev.Event,
		SessionID: ev.SessionID,
		ReqID:     ev.ReqID,
		Title:     ev.Title,
		Body:      ev.Body,
		Timestamp: ev.Timestamp.UTC().Format(time.RFC3339),
	})
	if err != nil {
		return err
	}
	status, body, err := n.do(ctx, http.MethodPost, endpoint, "application/json", payload)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("webhook status %d: %s", status, truncate(body))
	}
	return nil
}

func (n *Notifier) do(ctx context.Context, method, endpoint, contentType string, payload []byte) (int, string, error) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return 0, "", err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := n.client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	return resp.StatusCode, string(data), nil
}

func truncate(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 256 {
		return s[:256] + "..."
	}
	return s
}
