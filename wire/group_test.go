package wire

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/contracts"
)

type groupContractField struct {
	Type     string `json:"type"`
	Optional bool   `json:"optional"`
}

func TestGroupWireMatchesContract(t *testing.T) {
	raw, err := contracts.Snapshots.ReadFile("group-wire-v1.json")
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
	structures := []any{
		GroupEvent{}, GroupView{}, GroupMemberView{}, GroupTopicView{},
		GroupMessageView{}, GroupMinutesView{}, GroupLatestMinutesView{}, GroupFileView{},
		PlanSourceView{}, PlanSummaryView{}, PlanDocView{},
	}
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

func groupContractType(typ reflect.Type) string {
	if typ == reflect.TypeFor[time.Time]() {
		return "string"
	}
	switch typ.Kind() {
	case reflect.Pointer:
		return groupContractType(typ.Elem())
	case reflect.Slice:
		return groupContractType(typ.Elem()) + "[]"
	case reflect.String:
		return "string"
	case reflect.Bool:
		return "boolean"
	case reflect.Int, reflect.Int64, reflect.Uint64, reflect.Float64:
		return "number"
	case reflect.Map:
		return "Record<" + groupContractType(typ.Key()) + ", " + groupContractType(typ.Elem()) + ">"
	default:
		return typ.Name()
	}
}
