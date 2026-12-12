package relay

import (
	"slices"
	"testing"
	"time"

	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/relay/relaytest/testfixture"
	"github.com/lumenlanai/kite/relay/schedule"
)

var writeSnapshot = relaytest.WriteSnapshot

func TestFrameHandlerSnapshot(t *testing.T) {
	entries := map[string]string{"handleDaemonFrame": "daemon_up", "handleDaemonConnectionFrame": "daemon_up", "handleWebCommandCtx": "web_down", "handleAdminWebFrame": "web_down"}
	writeSnapshot(t, "../../contracts/relay-core-frame-handlers.json", "UPDATE_FRAME_HANDLERS", relaytest.SnapshotFrameRows(t, ".", entries, nil))
}

func TestLoopRegistrySnapshot(t *testing.T) {
	loopRegistry.Lock()
	items := slices.Clone(loopRegistry.items)
	loopRegistry.Unlock()
	snapshot := testfixture.LoopSnapshot{Items: make([]testfixture.LoopRow, 0, len(items))}
	for _, item := range items {
		snapshot.Items = append(snapshot.Items, testfixture.LoopRow{Lane: item.lane, Name: item.name, Phase: string(item.phase)})
	}
	testfixture.SortLoops(snapshot.Items)
	testfixture.CheckStartedLoops(t, ".", "relay", &snapshot)
	type scheduledLoop struct {
		Name          string         `json:"name"`
		Every         time.Duration  `json:"every"`
		Scope         schedule.Scope `json:"scope"`
		FixedInterval bool           `json:"fixedInterval"`
	}
	got := make([]scheduledLoop, 0, 1)
	for _, spec := range newRelaySchedule(newTestApp(), nil).Snapshot() {
		if spec.Name == "gr.bots.tick" {
			got = append(got, scheduledLoop{spec.Name, spec.Every, spec.Scope, spec.FixedInterval})
		}
	}
	want := []scheduledLoop{{"gr.bots.tick", 15 * time.Second, schedule.Global, true}}
	if !slices.Equal(got, want) {
		t.Fatalf("automation schedule = %+v, want %+v", got, want)
	}
	writeSnapshot(t, "../../contracts/relay-core-loops.json", "UPDATE_RELAY_LOOPS", struct {
		testfixture.LoopSnapshot
		Scheduled []scheduledLoop `json:"scheduled"`
	}{snapshot, got})
}
