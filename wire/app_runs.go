package wire

import (
	"encoding/json"
	"time"
)

const TypeAppRunPhase Type = "app_run.phase"
const TypeAppRunRequest Type = "app_run.request"
const TypeAppRunResult Type = "app_run.result"
const TypeAppRunCancel Type = "app_run.cancel"
const TypeAppRunReceipt Type = "app_run.receipt"

type AppUploadSlot struct {
	Key     string            `json:"key"`
	URL     string            `json:"url"`
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers"`
}
type AppWorkTicket struct {
	V         int             `json:"v"`
	Kind      string          `json:"kind"`
	ExpiresAt time.Time       `json:"expiresAt"`
	MaxBytes  int64           `json:"maxBytes,omitempty"`
	Uploads   []AppUploadSlot `json:"uploads,omitempty"`
	Token     string          `json:"token,omitempty"` // relay only; never included in a daemon request
}
type AppRunRequest struct {
	RunID      string          `json:"runId"`
	Kind       string          `json:"kind"`
	Agent      string          `json:"agent"`
	Skill      string          `json:"skill"`
	Locale     string          `json:"locale"`
	Input      json.RawMessage `json:"input"`
	WorkTicket AppWorkTicket   `json:"workTicket"`
}
type AppRunImage struct {
	Key    string `json:"key"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}
type AppRunResult struct {
	RunID        string        `json:"runId"`
	State        string        `json:"state"`
	EndCode      string        `json:"endCode"`
	AgentVersion string        `json:"agentVersion,omitempty"`
	Images       []AppRunImage `json:"images,omitempty"`
}
type AppRunCancel struct {
	RunID string `json:"runId"`
}
type AppRunReceipt struct {
	RunID    string `json:"runId"`
	Received bool   `json:"received"`
}

type AppRunStep struct {
	Phase string    `json:"phase"`
	At    time.Time `json:"at"`
}

type AppRunPhase struct {
	RunID string    `json:"runId"`
	Phase string    `json:"phase"`
	At    time.Time `json:"at"`
}

// CreatorPhaseValid checks membership in the server-side phase list.
func CreatorPhaseValid(kind, phase string) bool {
	switch phase {
	case "connecting", "preparing", "thinking":
		return kind == "image" || kind == "site"
	case "painting", "collecting", "uploading":
		return kind == "image"
	case "writing", "publishing":
		return kind == "site"
	}
	return false
}
