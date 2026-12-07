package tokcount

import (
	"encoding/json"
	"os"
	"testing"
)

func TestTokenEstimateIsUpperBoundOfRecordedCounts(t *testing.T) {
	data, err := os.ReadFile("testdata/calibration.json")
	if err != nil {
		t.Fatal(err)
	}
	var recording struct {
		Samples []struct {
			ID, Text      string
			Claude, Codex int
		} `json:"samples"`
	}
	if err := json.Unmarshal(data, &recording); err != nil || len(recording.Samples) < 3 {
		t.Fatalf("invalid calibration: %v", err)
	}
	for _, sample := range recording.Samples {
		t.Run(sample.ID, func(t *testing.T) {
			got := Estimate(sample.Text)
			if sample.Claude <= 0 || sample.Codex <= 0 || got < sample.Claude || got < sample.Codex {
				t.Fatalf("estimate %d, recorded Claude %d, Codex %d", got, sample.Claude, sample.Codex)
			}
		})
	}
}
