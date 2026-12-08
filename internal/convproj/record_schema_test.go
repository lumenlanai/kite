package convproj

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/internal/convrecordtest"
)

// Validate the schema vocabulary used by our extensible record contract. This
// checks serialized data, including nested subtasks, rather than source text.
func validateRecordSchema(root, schema map[string]any, value any) error {
	return convrecordtest.ValidateObject(root, schema, value)
}

func TestConvRecordSchema(t *testing.T) {
	raw, err := os.ReadFile("../../contracts/conv-record.v1.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	if err = json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	p := New(Options{SessionID: "s-schema", Vendor: VendorDSH})
	p.DSHUser("u", "记录正文", 1000, "", "kite", nil, nil)
	record := p.Record(RecordOptions{MachineID: "m1", Vendor: VendorDSH, StartedAt: 1000, EndedAt: 2000, Complete: true})
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err = json.Unmarshal(data, &value); err != nil {
		t.Fatal(err)
	}
	if err = validateRecordSchema(schema, schema, value); err != nil {
		t.Fatal(err)
	}
	props := schema["properties"].(map[string]any)
	typ := reflect.TypeOf(record)
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		key := strings.Split(field.Tag.Get("json"), ",")[0]
		if _, ok := props[key]; !ok {
			t.Fatalf("schema missing record field %s", key)
		}
	}
	for _, key := range []string{"schema", "version", "sessionId", "machineId", "vendor", "startedAt", "endedAt", "outcome", "source", "complete", "items", "lastSeq", "counts"} {
		old := value[key]
		delete(value, key)
		if validateRecordSchema(schema, schema, value) == nil {
			t.Fatalf("accepts missing %s", key)
		}
		value[key] = old
	}
	fixtureRaw, err := os.ReadFile("../../wire/testdata/conv_subtask.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture map[string]any
	if err = json.Unmarshal(fixtureRaw, &fixture); err != nil {
		t.Fatal(err)
	}
	value["items"] = fixture["items"]
	if err = validateRecordSchema(schema, schema, value); err != nil {
		t.Fatal(err)
	}
	// Legacy records remain valid without a subtask; unknown added fields are
	// intentionally accepted, because adding fields does not raise version 1.
	value["futureField"] = "extensible"
	if err = validateRecordSchema(schema, schema, value); err != nil {
		t.Fatal(err)
	}
}
