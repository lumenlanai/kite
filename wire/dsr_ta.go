package wire

import (
	"fmt"
	"strconv"
	"strings"
)

const DaemonGenerationPrefix = "d:"

// DaemonGeneration is reserved for native turns with no relay input boundary.
// The session ID is opaque and may contain colons; the last colon separates uint64.
// Sequence is positive, canonical decimal, monotonic within the session, never reused
// across runIds (TA must persist the counter or seed above its persisted watermark).
func DaemonGeneration(sessionID string, sequence uint64) (string, error) {
	if sessionID == "" || strings.TrimSpace(sessionID) != sessionID || strings.ContainsAny(sessionID, "\r\n\t") || sequence == 0 {
		return "", fmt.Errorf("invalid daemon generation")
	}
	return DaemonGenerationPrefix + sessionID + ":" + strconv.FormatUint(sequence, 10), nil
}

// DaemonGenerationSeq 取出合法 daemon 代际里的序号；不是这个会话的合法自签代际时 ok=false。
// relay 的 ACP 收轮放宽用它挡旧代际：序号必须严格大于已记账的水位。
func DaemonGenerationSeq(generation, sessionID string) (uint64, bool) {
	prefix := DaemonGenerationPrefix + sessionID + ":"
	if !strings.HasPrefix(generation, prefix) {
		return 0, false
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(generation, prefix), 10, 64)
	if err != nil || n == 0 {
		return 0, false
	}
	canonical, err := DaemonGeneration(sessionID, n)
	if err != nil || canonical != generation {
		return 0, false
	}
	return n, true
}

func ValidateDaemonGeneration(generation, sessionID string) bool {
	prefix := DaemonGenerationPrefix + sessionID + ":"
	if !strings.HasPrefix(generation, prefix) {
		return false
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(generation, prefix), 10, 64)
	if err != nil {
		return false
	}
	canonical, err := DaemonGeneration(sessionID, n)
	return err == nil && canonical == generation
}
