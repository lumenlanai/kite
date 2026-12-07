package daemon

import (
	"bytes"
	"encoding/json"
	"time"
)

type claudeModelSwitch struct {
	effort string
	at     time.Time
}

// Both native readers use one small schema and prefilter unrelated lines before decoding.
type nativeRunOptionsRecord struct {
	Type    string    `json:"type"`
	At      time.Time `json:"timestamp"`
	Message struct {
		Model   string          `json:"model"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	Payload struct {
		Type            string `json:"type"`
		Model           string `json:"model"`
		Effort          string `json:"effort"`
		ReasoningEffort string `json:"reasoning_effort"`
		ThreadSettings  struct {
			Model  string `json:"model"`
			Effort string `json:"reasoning_effort"`
		} `json:"thread_settings"`
	} `json:"payload"`
}

func (t *codexPanelTailer) observeOptionsLine(line []byte) {
	if t.sup == nil || !bytes.Contains(line, []byte("turn_context")) && !bytes.Contains(line, []byte("thread_settings_applied")) {
		return
	}
	var record nativeRunOptionsRecord
	if json.Unmarshal(line, &record) != nil || record.At.Before(t.spawnedAt) {
		return
	}
	if record.Type == "turn_context" {
		effort := record.Payload.Effort
		if effort == "" {
			effort = record.Payload.ReasoningEffort
		}
		t.sup.observeInitialOptions(t.sessionID, record.Payload.Model, effort, record.At)
	} else if record.Type == "event_msg" && record.Payload.Type == "thread_settings_applied" {
		t.sup.changeSessionOptions(t.sessionID, record.Payload.ThreadSettings.Model, record.Payload.ThreadSettings.Effort, "user_switch", record.At)
	}
}
