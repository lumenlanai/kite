package argcheck

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestContentHashCanonicalNumbersAndObjects(t *testing.T) {
	hash := func(raw string) string {
		t.Helper()
		v, err := decode([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		h, err := ContentHash(v.(map[string]any))
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	a := hash(`{"n":1,"nested":{"b":2,"a":0},"idempotencyKey":"ignored"}`)
	for _, raw := range []string{`{"nested":{"a":-0.00,"b":2.00},"n":1e0}`, `{"n":1000e-3,"nested":{"b":20e-1,"a":0e999999999999}}`} {
		if hash(raw) != a {
			t.Fatal("same number/value changed fingerprint", raw)
		}
	}
	if hash(`{"n":9007199254740992}`) == hash(`{"n":9007199254740993}`) {
		t.Fatal("integer precision lost")
	}
	if hash(`{"n":1e999999999999}`) != hash(`{"n":10e999999999998}`) {
		t.Fatal("huge exponent not canonical")
	}
	if hash(`{"n":"1"}`) == hash(`{"n":1}`) {
		t.Fatal("string became number")
	}
}
func TestKeyDerivesAfterNormalizationAndValidation(t *testing.T) {
	tool := Tool{Name: "test.write", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"n": map[string]any{"type": "integer"}, "idempotencyKey": map[string]any{"type": "string"}}, "required": []string{"n", "idempotencyKey"}, "additionalProperties": false}}
	hashes := []string{}
	var meta Idempotency
	facts := CallerFacts{Idempotency: &meta, ResolveKey: func(tool, hash string) (Idempotency, error) {
		hashes = append(hashes, hash)
		return Idempotency{Key: "auto-test", Derived: true}, nil
	}}
	for _, raw := range []string{`{"n":"1"}`, `{"N":1.0}`} {
		out, notes, err := Check(tool, facts, json.RawMessage(raw))
		if err != nil || len(notes) == 0 || meta.Key != "auto-test" {
			t.Fatalf("%s %v %v", out, notes, err)
		}
	}
	if hashes[0] != hashes[1] {
		t.Fatal("not normalized before fingerprint")
	}
	if _, _, err := Check(tool, facts, json.RawMessage(`{"n":1,"bad":true}`)); err == nil || len(hashes) != 2 {
		t.Fatal("invalid input touched registry")
	}
	if _, _, err := Check(tool, facts, json.RawMessage(`{"n":1,"idempotencyKey":"explicit"}`)); err != nil || len(hashes) != 2 || meta.Derived {
		t.Fatal("explicit key changed")
	}
	tool.InputSchema["x-idempotency"] = "explicit"
	tool.InputSchema["x-idempotencyReason"] = "charge requires an explicit retry key"
	_, _, err := Check(tool, facts, json.RawMessage(`{"n":1}`))
	if err == nil || err.Code != "idempotency_key_required" || err.Reason == "" || !strings.Contains(err.Message(), err.Reason) || len(hashes) != 2 {
		t.Fatal(err)
	}
}

func TestBlankIdempotencyKeysAreMissing(t *testing.T) {
	tool := Tool{Name: "blank.write", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"idempotencyKey": map[string]any{"type": "string", "minLength": 1, "pattern": `\S`}}, "required": []string{"idempotencyKey"}, "additionalProperties": false}}
	calls := 0
	facts := CallerFacts{ResolveKey: func(tool, hash string) (Idempotency, error) {
		calls++
		return Idempotency{Key: "auto-blank", Derived: true}, nil
	}}
	for _, raw := range []string{`{"idempotencyKey":""}`, `{"idempotencyKey":" \t\n"}`, `{"idemKey":" "}`} {
		tool.InputSchema["properties"].(map[string]any)["idempotencyKey"].(map[string]any)["x-aliases"] = []string{"idemKey"}
		out, _, err := Check(tool, facts, json.RawMessage(raw))
		if err != nil || string(out) != `{"idempotencyKey":"auto-blank"}` {
			t.Fatal(string(out), err)
		}
		tool.InputSchema["x-idempotency"] = "explicit"
		_, _, err = Check(tool, facts, json.RawMessage(raw))
		if err == nil || err.Code != "idempotency_key_required" {
			t.Fatal(err)
		}
		delete(tool.InputSchema, "x-idempotency")
	}
	if calls != 3 {
		t.Fatal(calls)
	}
}

func TestBlankUnsupportedKeyRemainsUnknown(t *testing.T) {
	tool := Tool{Name: "unsupported", InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}}
	_, _, err := Check(tool, CallerFacts{}, json.RawMessage(`{"idempotencyKey":" "}`))
	if err == nil || len(err.Problems) != 1 || err.Problems[0].Issue != "unknown" {
		t.Fatal(err)
	}
	tool.InputSchema["properties"] = map[string]any{"idempotencyKey": map[string]any{"type": "string"}}
	tool.InputSchema["x-idempotency"] = "explicit"
	_, _, err = Check(tool, CallerFacts{}, json.RawMessage(`{"idempotencyKey":" "}`))
	if err == nil || err.Code != "idempotency_key_required" {
		t.Fatal(err)
	}
	_, _, err = Check(tool, CallerFacts{}, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal("optional preview without a key changed", err)
	}
}
