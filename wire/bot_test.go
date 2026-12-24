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

func TestBotWireMatchesContract(t *testing.T) {
	raw, err := contracts.Snapshots.ReadFile("bot-wire-v1.json")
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
	if snapshot.Version != 1 {
		t.Fatalf("contract version = %d, want 1", snapshot.Version)
	}
	structures := []any{BotTrigger{}, BotDelivery{}, BotLimits{}, BotView{}, BotRunBrief{}, BotRunView{}, BotDeliveryReceipt{}, BotConfirmBrief{}, AgentAutomationCap{}, AgentAutomationWriteCap{}, BotEvent{}}
	if len(snapshot.Structures) != len(structures) {
		t.Fatalf("contract lists %d types, Go has %d", len(snapshot.Structures), len(structures))
	}
	for _, value := range structures {
		typ := reflect.TypeOf(value)
		t.Run(typ.Name(), func(t *testing.T) {
			fields := make(map[string]groupContractField)
			for _, field := range reflect.VisibleFields(typ) {
				if !field.IsExported() {
					continue
				}
				tag := field.Tag.Get("json")
				if field.Anonymous && tag == "" {
					continue
				}
				name, suffix, _ := strings.Cut(tag, ",")
				if name == "-" {
					continue
				}
				if name == "" {
					name = field.Name
				}
				fields[name] = groupContractField{
					Type:     groupContractType(field.Type),
					Optional: slices.Contains(strings.Split(suffix, ","), "omitempty"),
				}
			}
			if want := snapshot.Structures[typ.Name()].Fields; !maps.Equal(fields, want) {
				t.Fatalf("Go fields = %v\ncontract fields = %v", fields, want)
			}
		})
	}
}
