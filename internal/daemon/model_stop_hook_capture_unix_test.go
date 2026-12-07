//go:build !windows

package daemon

import (
	"encoding/json"
	"io"
	"os"
	"testing"
	"time"
)

// This helper is executed by the real CLI hook/notify, not by a fake CLI. It
// records only the controlled local-stub payload inside the test's private dir.
func TestModelStopHookCaptureProcess(t *testing.T) {
	if os.Getenv("KITE_MODEL_STOP_CAPTURE") != "1" {
		return
	}
	args := os.Args
	sep := -1
	for i, s := range args {
		if s == "--" {
			sep = i
			break
		}
	}
	if sep < 0 || sep+2 >= len(args) {
		os.Exit(2)
	}
	kind, path := args[sep+1], args[sep+2]
	payload := []byte(nil)
	if len(args) > sep+3 {
		payload = []byte(args[sep+3])
	} else {
		payload, _ = io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	}
	row, _ := json.Marshal(map[string]any{"kind": kind, "at": time.Now().UTC().Format(time.RFC3339Nano), "payload": json.RawMessage(payload)})
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		os.Exit(3)
	}
	_, err = f.Write(append(row, '\n'))
	_ = f.Close()
	if err != nil {
		os.Exit(4)
	}
	os.Exit(0)
}
