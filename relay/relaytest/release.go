package relaytest

import (
	"embed"
	"testing"
)

// Both the release plugin and the core lane poller replay these same GitHub responses.
//
//go:embed testdata/release-actions-recorded/*.json
var relaytestReleaseResponses embed.FS

func ReleaseRecording(t testing.TB) (string, []byte, map[string][]byte) {
	t.Helper()
	read := func(name string) []byte {
		b, err := relaytestReleaseResponses.ReadFile("testdata/release-actions-recorded/" + name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	jobs := map[string][]byte{}
	for _, id := range []string{"1000000007", "1000000006", "1000000005", "1000000004", "1000000003", "1000000002", "1000000001"} {
		jobs[id] = read("jobs-" + id)
	}
	return "1234567890abcdef1234567890abcdef12345678", read("runs"), jobs
}
