package relay

import (
	"context"
	"encoding/json"
	"testing"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func TestMachineUpdateStatusReportsLastDownload(t *testing.T) {
	a := NewApp(&Config{}, zap.NewNop())
	seedOwnedMachine(a, "owner", "m1", "")
	read := func() map[string]json.RawMessage {
		t.Helper()
		out, err := a.machineUpdateStatus(context.Background(), "owner", "m1", "")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	if _, ok := read()["lastDownload"]; ok {
		t.Fatal("unreported download appeared")
	}
	want := wire.UpdateDownload{Version: "v1.2.3", Mode: wire.UpdateDownloadDelta, Bytes: 123}
	a.registry.SetLastUpdateDownload("m1", &want)
	var got wire.UpdateDownload
	if err := json.Unmarshal(read()["lastDownload"], &got); err != nil || got != want {
		t.Fatalf("lastDownload = %+v, err %v", got, err)
	}
	a.registry.SetLastUpdateDownload("m1", nil)
	if _, ok := read()["lastDownload"]; ok {
		t.Fatal("old observation survived a hello with no observation")
	}
}
