package wire

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/contracts"
)

// 观察清单的 Go 视图与 contracts/watchlist-wire-v1.json 逐字段一致；网页侧由 dsrContract.test.ts 与同一份契约比对。
func TestWatchlistWireMatchesContract(t *testing.T) {
	raw, err := contracts.Snapshots.ReadFile("watchlist-wire-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var snapshot struct {
		Version    int `json:"version"`
		Structures map[string]struct {
			Fields map[string]groupContractField `json:"fields"`
		} `json:"structures"`
	}
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatal(err)
	}
	structures := []any{SessionWatchlist{}, WatchlistWatch{}, WatchlistStep{}, WatchlistTimer{}}
	if snapshot.Version != 1 || len(snapshot.Structures) != len(structures) {
		t.Fatalf("contract version=%d types=%d, want version 1 with %d types", snapshot.Version, len(snapshot.Structures), len(structures))
	}
	for _, value := range structures {
		typ := reflect.TypeOf(value)
		fields := map[string]groupContractField{}
		for _, field := range reflect.VisibleFields(typ) {
			name, suffix, _ := strings.Cut(field.Tag.Get("json"), ",")
			fields[name] = groupContractField{Type: groupContractType(field.Type), Optional: slices.Contains(strings.Split(suffix, ","), "omitempty")}
		}
		if want := snapshot.Structures[typ.Name()].Fields; !maps.Equal(fields, want) {
			t.Fatalf("%s: Go fields = %v\ncontract fields = %v", typ.Name(), fields, want)
		}
	}
	if DSRFrames()[TypeSessionWaits] == nil {
		t.Fatal("session.waits must stay registered and unchanged")
	}
}
