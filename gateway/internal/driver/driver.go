// Package driver defines the uniform multi-agent abstraction used by the
// gateway. Concrete drivers (agy, codex, ...) translate their native protocol
// into this interface and into UnifiedEvent values.
package driver

import (
	"context"
	"encoding/json"
	"errors"
)

// Canonical UnifiedEvent kinds. These values are part of the public gateway
// contract (WebSocket frames and, from M2 on, persisted event streams).
const (
	KindTextDelta         = "text_delta"
	KindThoughtDelta      = "thought_delta"
	KindToolCall          = "tool_call"
	KindToolUpdate        = "tool_update"
	KindPlan              = "plan"
	KindSessionInfo       = "session_info"
	KindUsage             = "usage"
	KindPermissionRequest = "permission_request"
	KindTurnDone          = "turn_done"
	KindError             = "error"
	// KindNativeSessionBound is emitted when a driver binds a deferred native
	// session id (Codex thread_id) to a gateway session.
	KindNativeSessionBound = "native_session_bound"
	// KindAvailableCommands is emitted when an ACP agent publishes its slash
	// command catalog (`available_commands_update`).
	KindAvailableCommands = "available_commands"
	// KindUserMessageDelta is used only while importing replayed native
	// history: a chunk of a user message that was sent before the gateway
	// knew about the session.
	KindUserMessageDelta = "user_msg_delta"
)

// Common driver errors.
var (
	// ErrPromptInProgress is returned when a second turn is submitted while
	// one is already in flight for the same session.
	ErrPromptInProgress = errors.New("driver: prompt already in progress for session")
	// ErrSessionNotFound is returned for unknown native session ids.
	ErrSessionNotFound = errors.New("driver: session not found")
	// ErrPermissionNotFound is returned when deciding an already-resolved or
	// unknown permission request.
	ErrPermissionNotFound = errors.New("driver: permission request not found")
	// ErrUnsupported is returned for capabilities a driver does not expose.
	ErrUnsupported = errors.New("driver: operation not supported")
	// ErrOutsideAllowedRoot is returned for cwd/attachment path escapes.
	ErrOutsideAllowedRoot = errors.New("driver: path outside allowed root")
	// ErrDriverClosed is returned after Stop has been called.
	ErrDriverClosed = errors.New("driver: driver is closed")
	// ErrEmptyPrompt is returned for an empty text/attachment prompt.
	ErrEmptyPrompt = errors.New("driver: prompt is empty")
	// ErrTurnSteered is returned by Prompt/Steer when the turn was superseded
	// by a newer steering prompt. The superseding turn owns the stream now, so
	// the caller must not emit turn_done, mark idle or drain the queue.
	ErrTurnSteered = errors.New("driver: turn superseded by steering prompt")
	// ErrSteerUnsupported is returned when a driver has no native mid-turn
	// steering and the caller must fall back to cancel + next prompt.
	ErrSteerUnsupported = errors.New("driver: native steering unsupported")
	// ErrNoActiveTurn is returned by Steer when no turn is in flight to hand
	// off to (usually a benign race with a turn that just finished).
	ErrNoActiveTurn = errors.New("driver: no active turn to steer")
)

// DriverCapabilities describes the optional behaviours of a driver.
type DriverCapabilities struct {
	InteractivePermissions bool `json:"interactivePermissions"`
	SupportsCancel         bool `json:"supportsCancel"`
	SupportsResume         bool `json:"supportsResume"`
	SupportsImages         bool `json:"supportsImages"`
	SupportsConfigOptions  bool `json:"supportsConfigOptions"`
}

// DriverInfo describes a driver for /api/drivers and /api/health.
type DriverInfo struct {
	ID           string             `json:"id"`
	Name         string             `json:"name"`
	Protocol     string             `json:"protocol"`
	Available    bool               `json:"available"`
	Capabilities DriverCapabilities `json:"capabilities"`
}

// Attachment references a file uploaded to the gateway.
type Attachment struct {
	Path     string `json:"path"`
	MimeType string `json:"mimeType"`
	Name     string `json:"name"`
}

// PromptInput is one user turn.
type PromptInput struct {
	Text        string       `json:"text"`
	Attachments []Attachment `json:"attachments,omitempty"`
}

// AvailableCommand is one slash command advertised by an ACP agent. Only the
// fields needed by the mobile `/` palette are kept.
type AvailableCommand struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// ConfigDecorator is an optional driver capability: it augments a raw
// configOptions payload before it is persisted or returned to clients. Drivers
// use it for gateway-only virtual choices (for example AGY's YOLO mode) so
// historical sessions and the welcome page expose them immediately.
type ConfigDecorator interface {
	DecorateConfigOptions(raw json.RawMessage) json.RawMessage
}

// SessionCommandsProvider is an optional driver capability: it exposes the
// most recent slash-command catalog captured for a native session. The server
// merges this into GET /api/sessions/{id} and the WS session_state snapshot.
type SessionCommandsProvider interface {
	AvailableCommands(nativeSessionID string) json.RawMessage
}

// UnsolicitedEventSink is an optional driver capability: it lets the server
// subscribe to session updates arriving outside an active Prompt() turn
// (for example background timer/schedule wakeups after a turn completes).
type UnsolicitedEventSink interface {
	SetUnsolicitedEventHandler(fn func(nativeSessionID string, ev UnifiedEvent))
}

// SessionInitResult is the normalized result of NewSession/LoadSession.
type SessionInitResult struct {
	NativeSessionID string          `json:"nativeSessionId"`
	Models          json.RawMessage `json:"models,omitempty"`
	Modes           json.RawMessage `json:"modes,omitempty"`
	ConfigOptions   json.RawMessage `json:"configOptions,omitempty"`
}

// UnifiedEvent is one normalized streaming event.
type UnifiedEvent struct {
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
}

// Event builds a UnifiedEvent from a JSON-marshalable payload. It panics on
// programmer error (a non-marshalable payload) to keep the streaming path
// allocation-free and simple; payloads are always gateway-owned structs.
func Event(kind string, payload any) UnifiedEvent {
	raw, err := json.Marshal(payload)
	if err != nil {
		panic("driver: marshal event payload: " + err.Error())
	}
	return UnifiedEvent{Kind: kind, Payload: raw}
}

// AgentDriver is the uniform interface every agent integration implements.
type AgentDriver interface {
	Info() DriverInfo
	Start(ctx context.Context) error
	Stop() error
	NewSession(ctx context.Context, cwd string, opts map[string]any) (*SessionInitResult, error)
	LoadSession(ctx context.Context, nativeSessionID, cwd string) (*SessionInitResult, error)
	Prompt(ctx context.Context, nativeSessionID string, cwd string, input PromptInput, emit func(UnifiedEvent)) error
	Cancel(ctx context.Context, nativeSessionID string) error
	SetConfigOption(ctx context.Context, nativeSessionID, configID, value string) (json.RawMessage, error)
	RespondPermission(ctx context.Context, nativeSessionID string, rpcID json.RawMessage, optionID string, cancelled bool) error
}

// SteerableDriver is an optional driver capability that supports handing an
// in-flight turn over to a newer prompt without cancelling the agent.
type SteerableDriver interface {
	SupportsSteer() bool
	Steer(ctx context.Context, nativeSessionID, cwd string, input PromptInput, emit func(UnifiedEvent)) error
}

// QuotaBucket represents one remaining-quota or credit pool reported by a CLI.
type QuotaBucket struct {
	ID                string   `json:"id"`
	Group             string   `json:"group,omitempty"`
	Label             string   `json:"label"`
	Window            string   `json:"window,omitempty"`            // "5h" | "weekly" | "plan" | "addon" | "credits"
	RemainingFraction *float64 `json:"remainingFraction,omitempty"` // 0..1 when known
	Used              *float64 `json:"used,omitempty"`
	Limit             *float64 `json:"limit,omitempty"`
	Remaining         *float64 `json:"remaining,omitempty"`
	Unit              string   `json:"unit,omitempty"`    // "%" | "credits"
	ResetAt           string   `json:"resetAt,omitempty"` // RFC3339 when valid (> 1971)
	Detail            string   `json:"detail,omitempty"`
}

// DriverQuota is one driver's live quota snapshot. From v2.4 the same type is
// also reused for external model-provider quota cards (Kind == "provider"),
// which may link several agent drivers (M:N) and carry bonus tool buckets.
type DriverQuota struct {
	DriverID      string        `json:"driverId"`
	Kind          string        `json:"kind,omitempty"` // "driver" | "provider"
	Name          string        `json:"name,omitempty"`
	LinkedDrivers []string      `json:"linkedDrivers,omitempty"` // e.g. ["codex", "qoder"]
	Supported     bool          `json:"supported"`
	Plan          string        `json:"plan,omitempty"`
	Account       string        `json:"account,omitempty"`
	FetchedAt     string        `json:"fetchedAt,omitempty"`
	Buckets       []QuotaBucket `json:"buckets,omitempty"`
	ExtraBuckets  []QuotaBucket `json:"extraBuckets,omitempty"`
	Error         string        `json:"error,omitempty"`
	Note          string        `json:"note,omitempty"`
}

// QuotaProvider is an optional driver capability that queries live account
// remaining quota/credits from the underlying CLI without consuming tokens.
type QuotaProvider interface {
	QueryQuota(ctx context.Context) (*DriverQuota, error)
}

// DefaultConfigProvider exposes default/available configOptions before a
// session exists.
type DefaultConfigProvider interface {
	DefaultConfigOptions(ctx context.Context) (json.RawMessage, error)
}

// ConfigOptionsQuery parameterizes a live configOptions lookup for drivers
// that support per-provider model catalogs or explicit remote refreshes.
type ConfigOptionsQuery struct {
	Provider string
	Refresh  bool
}

// DynamicConfigProvider is an optional extension of DefaultConfigProvider
// supporting provider-scoped lookups and explicit remote model refresh.
type DynamicConfigProvider interface {
	DefaultConfigProvider
	ConfigOptionsFor(ctx context.Context, query ConfigOptionsQuery) (json.RawMessage, error)
}

// NativeSessionInfo is one session discovered on the agent's own disk.
type NativeSessionInfo struct {
	NativeSessionID string `json:"nativeSessionId"`
	Cwd             string `json:"cwd"`
	Title           string `json:"title"`
	UpdatedAt       string `json:"updatedAt,omitempty"`
}

// NativeSessionLister is an optional driver capability: list sessions that
// already exist in the native agent's storage.
type NativeSessionLister interface {
	ListNativeSessions(ctx context.Context) ([]NativeSessionInfo, error)
}

// NativeSessionDeleter is an optional driver capability used to clean up
// temporary native sessions created while probing configOptions.
type NativeSessionDeleter interface {
	DeleteNativeSession(ctx context.Context, nativeSessionID string) error
}

// SessionImporter is an optional driver capability: load a native session
// while replaying its historical updates through onReplay. Drivers that
// implement it may also implement NativeSessionLister.
type SessionImporter interface {
	ImportSession(ctx context.Context, nativeSessionID, cwd string, onReplay func(UnifiedEvent)) (*SessionInitResult, error)
}
