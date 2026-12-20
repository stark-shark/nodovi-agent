// Package proto defines the agent<->relay frames. See protocol/PROTOCOL.md.
package proto

import "encoding/json"

const Version = 1

// Frame type names.
const (
	THello   = "hello"
	TWelcome = "welcome"
	TAdvert  = "advert"
	TReq     = "req"
	TStart   = "start"
	TChunk   = "chunk"
	TEnd     = "end"
	TError   = "error"
	TCancel  = "cancel"
	TDrain   = "drain"
	TApprove = "approve"
	// TKeysGet asks for the provider keys assigned to this machine; the relay
	// answers with TKeys (envelopes only this machine can open).
	TKeysGet = "keys.get"
	TKeys    = "keys"
	// Machine setup (llama.cpp settings, models to download): the agent asks
	// with config.get on connect and every few minutes, the relay also pushes
	// config when it changes, and the agent answers with config.status (and
	// sends it again as downloads progress).
	TConfigGet    = "config.get"
	TConfig       = "config"
	TConfigStatus = "config.status"
	// TDeprovisioned is the relay's last frame before it closes the
	// connection: the machine was removed or its organization suspended or
	// deleted. A notice only.
	TDeprovisioned = "deprovisioned"
	// TUpdate asks the agent to update itself to a released version (fleet
	// updates). Older agents ignore unknown frame types.
	TUpdate = "update"
)

// Update asks the agent to install a released agent version and restart.
type Update struct {
	Type    string `json:"type"`
	Version string `json:"version"` // "0.1.5", no "v"
}

// Deprovisioned says why the relay is disconnecting this machine for good.
type Deprovisioned struct {
	Type    string `json:"type"`
	Reason  string `json:"reason"` // removed | org_suspended | org_deleted | deleted
	Message string `json:"message,omitempty"`
}

// Allowlisted operations. Anything else is rejected by the agent.
const (
	OpChatCompletions = "chat.completions"
	// OpAgentRun runs an owner-configured harness with task text (async jobs).
	OpAgentRun = "agent.run"
	// OpBotChat runs one turn of a built-in bot, streaming events.
	OpBotChat = "bot.chat"
	// OpMCP forwards one tools/list or tools/call to an MCP server the owner exposed.
	OpMCP = "mcp.rpc"
	// OpModelLoad / OpModelUnload ask the backend to load or unload a model it
	// already knows (fleet management). Owner opt-in: remote_model_control.
	OpModelLoad   = "model.load"
	OpModelUnload = "model.unload"
	// OpModelDelete removes a model from the models folder (remote management).
	OpModelDelete = "model.delete"
)

// ControlModels in Advert.Control means the owner allows remote model load/unload
// and the backend supports it.
const ControlModels = "models"

// Envelope is used to peek at the type before full decoding.
type Envelope struct {
	Type string `json:"type"`
}

type Backend struct {
	Kind    string `json:"kind"`
	Version string `json:"version,omitempty"`
}

type Hello struct {
	Type           string  `json:"type"`
	V              int     `json:"v"`
	AgentVersion   string  `json:"agent_version"`
	Backend        Backend `json:"backend"`
	MaxConcurrency int     `json:"max_concurrency"`
	HW             *HW     `json:"hw,omitempty"`
	// EncKey is this machine's X25519 public key (base64url) for provider-key
	// delivery. Public; the private half never leaves the machine.
	EncKey string `json:"enc_key,omitempty"`
}

// HW is display-only machine info shown to the owner in the dashboard.
type HW struct {
	OS       string `json:"os,omitempty"`
	Arch     string `json:"arch,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	GPU      string `json:"gpu,omitempty"`
	VRAMMB   int    `json:"vram_total_mb,omitempty"` // total GPU memory across devices
}

type Welcome struct {
	Type           string `json:"type"`
	V              int    `json:"v"`
	SessionID      string `json:"session_id"`
	MaxConcurrency int    `json:"max_concurrency"`
	MaxBodyBytes   int    `json:"max_body_bytes"`
}

type Model struct {
	ID     string `json:"id"`
	Loaded bool   `json:"loaded"`
	// State is the backend's own state where it reports one (llama.cpp router
	// mode): loaded, loading, unloaded, sleeping, failed, downloading.
	State string `json:"state,omitempty"`
}

// ModelCtl is the body of a model.load or model.unload request.
type ModelCtl struct {
	Model string `json:"model"`
}

type Advert struct {
	Type   string  `json:"type"`
	Models []Model `json:"models"`
	// Harnesses lists the names (only) of harnesses configured on this machine.
	Harnesses []string `json:"harnesses,omitempty"`
	// Bots lists the names (only) of built-in bots configured on this machine.
	Bots []string `json:"bots,omitempty"`
	// BotBrains says where each bot's model runs: "local" or a cloud provider.
	BotBrains map[string]string `json:"bot_brains,omitempty"`
	// MCP lists the names (only) of MCP servers the owner exposed to remote callers.
	MCP []string `json:"mcp,omitempty"`
	// Control lists remote controls the owner allows ("models").
	Control []string `json:"control,omitempty"`
}

// MCPRPC is the body of an mcp.rpc request. Method is "tools/list" or "tools/call".
type MCPRPC struct {
	Server string          `json:"server"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// BotChat is the body of a bot.chat request.
type BotChat struct {
	Bot      string        `json:"bot"`
	Messages []ChatMessage `json:"messages"`
}

type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Approve carries a person's decision on a bot tool call (relay -> agent).
type Approve struct {
	Type   string `json:"type"`
	RID    string `json:"rid"`
	CallID string `json:"call_id"`
	Allow  bool   `json:"allow"`
}

// AgentRun is the body of an agent.run request.
type AgentRun struct {
	Harness string `json:"harness"`
	Input   string `json:"input"`
}

type Req struct {
	Type       string          `json:"type"`
	RID        string          `json:"rid"`
	Op         string          `json:"op"`
	Body       json.RawMessage `json:"body"`
	Stream     bool            `json:"stream"`
	DeadlineMS int             `json:"deadline_ms"`
	// Alias is the public model name; the agent rewrites `model` in responses to it.
	Alias string `json:"alias,omitempty"`
}

type Start struct {
	Type        string `json:"type"`
	RID         string `json:"rid"`
	Status      int    `json:"status"`
	ContentType string `json:"content_type"`
}

type Chunk struct {
	Type string `json:"type"`
	RID  string `json:"rid"`
	Seq  int    `json:"seq"`
	Data string `json:"data"`
}

type Usage struct {
	PromptTokens     int  `json:"prompt_tokens"`
	CompletionTokens int  `json:"completion_tokens"`
	Estimated        bool `json:"estimated,omitempty"`
}

type Timings struct {
	TotalMS int64  `json:"total_ms"`
	TTFTMS  *int64 `json:"ttft_ms,omitempty"`
}

type End struct {
	Type    string  `json:"type"`
	RID     string  `json:"rid"`
	Usage   *Usage  `json:"usage,omitempty"`
	Timings Timings `json:"timings"`
}

// Error codes.
const (
	ErrBackendUnavailable = "backend_unavailable"
	ErrBackend            = "backend_error"
	ErrBadRequest         = "bad_request"
	ErrTimeout            = "timeout"
	ErrOverloaded         = "overloaded"
	ErrOpNotAllowed       = "op_not_allowed"
	ErrCancelled          = "cancelled"
	ErrPolicyDenied       = "policy_denied"
	ErrHarnessNotFound    = "harness_not_found"
	ErrBotNotFound        = "bot_not_found"
	ErrMCPNotFound        = "mcp_server_not_found"
	ErrModelNotFound      = "model_not_found"
)

type Error struct {
	Type      string `json:"type"`
	RID       string `json:"rid"`
	Code      string `json:"code"`
	Message   string `json:"message"`
	Status    int    `json:"status"`
	Retryable bool   `json:"retryable"`
	Started   bool   `json:"started"`
}

type Cancel struct {
	Type string `json:"type"`
	RID  string `json:"rid"`
}

type Drain struct {
	Type string `json:"type"`
}

type KeysGet struct {
	Type string `json:"type"`
}

// DeliveredKey is one assigned provider key, sealed to this machine
// (see internal/keybox).
type DeliveredKey struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Label    string `json:"label"`
	BaseURL  string `json:"base_url,omitempty"`
	Envelope string `json:"envelope"`
}

// Keys is the full set of keys assigned to this machine right now; keys
// missing from it are no longer assigned.
type Keys struct {
	Type string         `json:"type"`
	Keys []DeliveredKey `json:"keys"`
}

type ConfigGet struct {
	Type string `json:"type"`
}

// Config carries the machine setup saved in the dashboard (see
// internal/manage.Config). Null means none has been saved.
type Config struct {
	Type   string          `json:"type"`
	Config json.RawMessage `json:"config"`
}

// ConfigStatus reports the setup in effect and download progress (see
// internal/manage.Status).
type ConfigStatus struct {
	Type   string `json:"type"`
	Status any    `json:"status"`
}
