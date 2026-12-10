package relay

import (
	"slices"
	"testing"

	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/relay/relaytest/testfixture"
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
	writeSnapshot(t, "../../contracts/relay-core-loops.json", "UPDATE_RELAY_LOOPS", snapshot)
}
