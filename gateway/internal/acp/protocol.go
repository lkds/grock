// Package acp implements the client side of the Agent Client Protocol (ACP)
// JSON-RPC 2.0 transport used by `agy acp`.
//
// The wire format is NDJSON: one JSON-RPC message per line on the child
// process' stdin/stdout. See DESIGN.md section 1.1 for the captured frames.
package acp

import (
	"encoding/json"
	"fmt"
	"strconv"
)

// JSONRPCVersion is the only protocol version this client emits.
const JSONRPCVersion = "2.0"

// ProtocolVersion is the ACP protocol version sent in initialize.
const ProtocolVersion = 1

// Request is an outgoing JSON-RPC request. ID is deliberately a
// json.RawMessage: ACP peers use both string and numeric ids, and the gateway
// must be able to echo a reverse request id verbatim.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// Response is a JSON-RPC response in either direction.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// Notification is an outgoing JSON-RPC notification (no id).
type Notification struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// RPCError is a JSON-RPC error object.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// Error implements error.
func (e *RPCError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if len(e.Data) > 0 && string(e.Data) != "null" {
		return fmt.Sprintf("acp rpc error %d: %s (%s)", e.Code, e.Message, string(e.Data))
	}
	return fmt.Sprintf("acp rpc error %d: %s", e.Code, e.Message)
}

// Incoming is the union of all incoming JSON-RPC message shapes. Exactly one
// of Method (request/notification) or Result/Error (response) is meaningful.
type Incoming struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// HasID reports whether the message carries a non-null id.
func (m *Incoming) HasID() bool {
	return len(m.ID) > 0 && string(m.ID) != "null"
}

// MarshalID converts a numeric request id into a json.RawMessage.
func MarshalID(id int64) json.RawMessage {
	return json.RawMessage(strconv.FormatInt(id, 10))
}

// ClientInfo identifies this gateway to the agent.
type ClientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// FSCapabilities declares whether the client provides filesystem methods.
type FSCapabilities struct {
	ReadTextFile  bool `json:"readTextFile"`
	WriteTextFile bool `json:"writeTextFile"`
}

// ClientCapabilities is the exact capability object required by DESIGN.md:
// the gateway disables fs and terminal delegation so agy uses its own tools.
type ClientCapabilities struct {
	FS       FSCapabilities `json:"fs"`
	Terminal bool           `json:"terminal"`
}

// InitializeParams is sent once per spawned ACP process.
type InitializeParams struct {
	ProtocolVersion    int                `json:"protocolVersion"`
	ClientInfo         ClientInfo         `json:"clientInfo"`
	ClientCapabilities ClientCapabilities `json:"clientCapabilities"`
}

// DefaultInitializeParams returns the verified capability declaration.
func DefaultInitializeParams(name, version string) InitializeParams {
	return InitializeParams{
		ProtocolVersion: ProtocolVersion,
		ClientInfo:      ClientInfo{Name: name, Version: version},
		ClientCapabilities: ClientCapabilities{
			FS:       FSCapabilities{ReadTextFile: false, WriteTextFile: false},
			Terminal: false,
		},
	}
}

// InitializeResult is the (loosely typed) response to initialize. Agent
// capabilities evolve independently, so they stay raw JSON.
type InitializeResult struct {
	ProtocolVersion   int             `json:"protocolVersion"`
	AgentCapabilities json.RawMessage `json:"agentCapabilities,omitempty"`
	AgentInfo         json.RawMessage `json:"agentInfo,omitempty"`
	AuthMethods       json.RawMessage `json:"authMethods,omitempty"`
}

// ContentBlock is an ACP prompt content block (text or image).
type ContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Data     string `json:"data,omitempty"`
	URI      string `json:"uri,omitempty"`
	Name     string `json:"name,omitempty"`
}

// TextBlock builds a text content block.
func TextBlock(text string) ContentBlock {
	return ContentBlock{Type: "text", Text: text}
}

// ImageBlock builds a base64 image content block.
func ImageBlock(mimeType, base64Data string) ContentBlock {
	return ContentBlock{Type: "image", MimeType: mimeType, Data: base64Data}
}

// NewSessionParams matches the verified `session/new` request.
type NewSessionParams struct {
	Cwd        string            `json:"cwd"`
	McpServers []json.RawMessage `json:"mcpServers"`
}

// NewSessionResult is the verified `session/new` response shape.
type NewSessionResult struct {
	SessionID     string          `json:"sessionId"`
	Models        json.RawMessage `json:"models,omitempty"`
	Modes         json.RawMessage `json:"modes,omitempty"`
	ConfigOptions json.RawMessage `json:"configOptions,omitempty"`
}

// LoadSessionParams matches `session/load`.
type LoadSessionParams struct {
	SessionID  string            `json:"sessionId"`
	Cwd        string            `json:"cwd"`
	McpServers []json.RawMessage `json:"mcpServers"`
}

// LoadSessionResult may or may not repeat the session id.
type LoadSessionResult struct {
	SessionID     string          `json:"sessionId,omitempty"`
	Models        json.RawMessage `json:"models,omitempty"`
	Modes         json.RawMessage `json:"modes,omitempty"`
	ConfigOptions json.RawMessage `json:"configOptions,omitempty"`
}

// PromptParams matches `session/prompt`.
type PromptParams struct {
	SessionID string         `json:"sessionId"`
	Prompt    []ContentBlock `json:"prompt"`
}

// Usage is the token accounting reported at end of turn.
type Usage struct {
	InputTokens      int `json:"inputTokens,omitempty"`
	OutputTokens     int `json:"outputTokens,omitempty"`
	CachedReadTokens int `json:"cachedReadTokens,omitempty"`
	ThoughtTokens    int `json:"thoughtTokens,omitempty"`
	TotalTokens      int `json:"totalTokens,omitempty"`
}

// PromptResult is returned when a turn finishes.
type PromptResult struct {
	StopReason string          `json:"stopReason"`
	Usage      json.RawMessage `json:"usage,omitempty"`
}

// CancelParams matches the id-less `session/cancel` notification.
type CancelParams struct {
	SessionID string `json:"sessionId"`
}

// SetConfigOptionParams matches `session/set_config_option`.
type SetConfigOptionParams struct {
	SessionID string `json:"sessionId"`
	ConfigID  string `json:"configId"`
	Value     string `json:"value"`
}

// SetConfigOptionResult carries the refreshed option list.
type SetConfigOptionResult struct {
	ConfigOptions json.RawMessage `json:"configOptions,omitempty"`
}

// SessionUpdateNotification is the params of a `session/update` notification.
type SessionUpdateNotification struct {
	SessionID string          `json:"sessionId"`
	Update    json.RawMessage `json:"update"`
}

// UpdateHeader extracts the discriminator from an update payload.
type UpdateHeader struct {
	SessionUpdate string `json:"sessionUpdate"`
}

// PermissionOption is one choice offered by the agent.
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind,omitempty"`
}

// RequestPermissionParams is the params of a reverse
// `session/request_permission` request.
type RequestPermissionParams struct {
	SessionID string             `json:"sessionId"`
	ToolCall  json.RawMessage    `json:"toolCall,omitempty"`
	Options   []PermissionOption `json:"options"`
}

// PermissionRequest is a normalized reverse request handed to the approval
// handler. RPCID must be echoed verbatim in the response.
type PermissionRequest struct {
	RPCID     json.RawMessage
	SessionID string
	ToolCall  json.RawMessage
	Options   []PermissionOption
}

// PermissionOutcome is the ACP permission result body.
type PermissionOutcome struct {
	Outcome  string `json:"outcome"`
	OptionID string `json:"optionId,omitempty"`
}

// PermissionResult wraps an outcome as expected by ACP.
type PermissionResult struct {
	Outcome PermissionOutcome `json:"outcome"`
}

// NewPermissionResult builds a selected/cancelled result.
func NewPermissionResult(optionID string, cancelled bool) PermissionResult {
	if cancelled {
		return PermissionResult{Outcome: PermissionOutcome{Outcome: "cancelled"}}
	}
	return PermissionResult{Outcome: PermissionOutcome{Outcome: "selected", OptionID: optionID}}
}

// SessionListItem is one entry of a `session/list` response.
type SessionListItem struct {
	SessionID string          `json:"sessionId"`
	Cwd       string          `json:"cwd,omitempty"`
	Title     string          `json:"title,omitempty"`
	UpdatedAt json.RawMessage `json:"updatedAt,omitempty"`
}

// SessionListResult is the `session/list` response.
type SessionListResult struct {
	Sessions []SessionListItem `json:"sessions"`
}
