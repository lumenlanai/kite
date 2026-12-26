package flows

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
)

// A run request is keyed by (user, caller's key) and a decision by the run and
// its plan digest, so neither needs a derived key. The ones below do.

func digest(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// StepKey identifies one attempt of one step. It is ops_calls.idem_key.
func StepKey(runID, group, stepID string, attempt int) string {
	return digest(runID, group, stepID, strconv.Itoa(attempt))
}

// JobPrefix marks the jobs a run sends to a computer.
const JobPrefix = "flow_"

// JobID names the job a step sends to a computer.
func JobID(stepKey string) string { return JobPrefix + stepKey[:24] }

// NoticeID is the delivery id of a notice: the same step stopping for the same
// reason on the same attempt is told once.
func NoticeID(runID, group, stepID string, attempt int, reason string) string {
	return "flow_notice_" + digest(runID, group, stepID, strconv.Itoa(attempt), reason)[:32]
}
