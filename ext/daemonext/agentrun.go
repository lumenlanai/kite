package daemonext

import (
	"encoding/json"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// HeadlessCall is one non-interactive agent call the core runs for a plugin: argv, permission
// mode and output streaming come from the core's per-vendor tables. The agent may write inside
// Dir. Readers: app_run.go.
type HeadlessCall struct {
	Vendor  string // already normalized with wire.VendorOf
	Prompt  string
	Dir     string // working directory
	Timeout time.Duration
	OnLine  func(line string) // each line of the streamed output; content stays on this machine
	// OnPhase receives "thinking" or "writing" transitions from the stream.
	OnPhase func(phase string)
}

// AgentRPC is a JSON-RPC session with a local agent process (one line per message).
// Readers: app_run_image.go.
type AgentRPC interface {
	Request(id int64, method string, params any) error
	Notify(method string, params any) error
	Lines() <-chan []byte
	Close() error
}

// AgentRPCMessage is one decoded line of an AgentRPC session. Readers: app_run_image.go; the
// core's quota and account probes decode the same shape.
type AgentRPCMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *AgentRPCError  `json:"error,omitempty"`
}

// AgentRPCError is the error member of an AgentRPCMessage.
type AgentRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// AgentAccount is the signed-in account of a local agent as its own CLI reports it.
// Readers: app_run_image.go.
type AgentAccount struct {
	Status       wire.AgentAccountStatus
	Fingerprint  string
	IdentityType string // "" when it cannot be read
	PlanType     string
}

// AgentQuota is a local agent's usage windows as its own CLI reports them.
// Readers: app_run_image.go.
type AgentQuota struct {
	Status  wire.AgentQuotaStatus
	Buckets []wire.AgentQuotaBucket
}
