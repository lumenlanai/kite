package argcheck_test

import (
	"encoding/json"
	"strings"
	"testing"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/mcptools/argcheck"
)

func testTool() argcheck.Tool {
	return argcheck.Tool{Name: "test", InputSchema: map[string]any{"type": "object", "additionalProperties": false, "required": []string{"body"}, "properties": map[string]any{
		"body":   map[string]any{"type": "string", "minLength": 1, "maxLength": 5, "x-aliases": []string{"text"}},
		"count":  map[string]any{"type": "integer", "minimum": 1, "maximum": 3},
		"active": map[string]any{"type": "boolean"},
		"kind":   map[string]any{"type": "string", "enum": []string{"note", "review"}, "default": "note", "x-valueAliases": map[string]any{"progress": "note"}},
		"tags":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"source": map[string]any{"type": "object", "x-defaultFrom": "caller_session", "properties": map[string]any{"kind": map[string]any{"type": "string"}, "ref": map[string]any{"type": "string"}}},
	}}}
}
func TestDeclaredNormalization(t *testing.T) {
	raw, notes, err := argcheck.Check(testTool(), argcheck.CallerFacts{SessionID: "s1"}, json.RawMessage(`{"TEXT":"你好","Count":"3","ACTIVE":"false","kind":"progress","tags":"one"}`))
	if err != nil {
		t.Fatal(err.Message())
	}
	var got map[string]any
	_ = json.Unmarshal(raw, &got)
	if got["body"] != "你好" || got["count"] != float64(3) || got["active"] != false || got["kind"] != "note" || len(notes) < 6 {
		t.Fatalf("%s notes=%v", raw, notes)
	}
	if got["source"].(map[string]any)["ref"] != "s1" {
		t.Fatal(got)
	}
}
func TestI4NoUndeclaredGuess(t *testing.T) {
	_, _, err := argcheck.Check(testTool(), argcheck.CallerFacts{}, json.RawMessage(`{"bdy":"x"}`))
	if err == nil {
		t.Fatal("undeclared spelling was guessed")
		return
	}
	found := false
	for _, p := range err.Problems {
		if p.Path == "bdy" && p.Issue == "unknown" && p.DidYouMean == "body" {
			found = true
		}
	}
	if !found {
		t.Fatal(err.Message())
	}
}
func TestI5UnknownArgumentsReported(t *testing.T) {
	_, _, err := argcheck.Check(testTool(), argcheck.CallerFacts{}, json.RawMessage(`{"body":"x","lines":2,"another":true}`))
	if err == nil {
		t.Fatal("unknown arguments silently discarded")
		return
	}
	seen := map[string]bool{}
	for _, p := range err.Problems {
		if p.Issue == "unknown" {
			seen[p.Path] = true
		}
	}
	if !seen["lines"] || !seen["another"] {
		t.Fatal(err.Message())
	}
}
func TestAliasConflictAndEqualValues(t *testing.T) {
	for _, raw := range []string{`{"body":"a","text":"b"}`, `{"body":"a","BODY":"b"}`} {
		_, _, err := argcheck.Check(testTool(), argcheck.CallerFacts{}, json.RawMessage(raw))
		if err == nil || err.Problems[0].Issue != "alias_conflict" {
			t.Fatalf("%s: %v", raw, err)
		}
	}
	_, notes, err := argcheck.Check(testTool(), argcheck.CallerFacts{}, json.RawMessage(`{"body":"a","text":"a"}`))
	if err != nil || len(notes) == 0 {
		t.Fatalf("%v %v", notes, err)
	}
}
func TestProblemsBoundsAndTypes(t *testing.T) {
	tool := testTool()
	for _, c := range []struct{ raw, issue string }{{`{"body":"abcdef"}`, "too_long"}, {`{"body":""}`, "too_short"}, {`{"body":"x","count":"2.5"}`, "type"}, {`{"body":"x","count":4}`, "out_of_range"}, {`{"body":"x","kind":"summary"}`, "enum"}, {`{"body":"x","active":"yes"}`, "type"}, {`{"body":"x"} {}`, "type"}} {
		_, _, err := argcheck.Check(tool, argcheck.CallerFacts{}, json.RawMessage(c.raw))
		if err == nil {
			t.Fatal(c.raw)
			return
		}
		found := false
		for _, p := range err.Problems {
			found = found || p.Issue == c.issue
		}
		if !found {
			t.Fatal(err.Message())
		}
	}
	_, _, err := argcheck.Check(tool, argcheck.CallerFacts{}, json.RawMessage(`{"a":1,"b":1,"c":1,"d":1,"e":1,"f":1,"g":1,"h":1,"i":1}`))
	if len(err.Problems) != 8 || err.Remaining != 2 || !strings.Contains(err.Message(), "还有 2 处") {
		t.Fatal(err)
	}
}
func TestSingleItemNestedJSON(t *testing.T) {
	tool := argcheck.Tool{Name: "batch", InputSchema: map[string]any{"type": "object", "additionalProperties": false, "x-singleItem": map[string]any{"into": "ops"}, "properties": map[string]any{"ops": map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"op"}, "properties": map[string]any{"op": map[string]any{"type": "string"}, "lane": map[string]any{"type": "object", "properties": map[string]any{"count": map[string]any{"type": "integer"}}}}}}}}}
	raw, _, err := argcheck.Check(tool, argcheck.CallerFacts{}, json.RawMessage(`{"op":"upsert_lane","lane":"{\"count\":\"2\"}"}`))
	if err != nil {
		t.Fatal(err.Message())
	}
	if !strings.Contains(string(raw), `"count":2`) {
		t.Fatal(string(raw))
	}
	raw, notes, err := argcheck.Check(tool, argcheck.CallerFacts{}, json.RawMessage(`"{\"op\":\"x\"}"`))
	if err != nil || string(raw) != `{"ops":[{"op":"x"}]}` || len(notes) == 0 || !strings.HasPrefix(notes[0], "$") {
		t.Fatalf("raw=%s notes=%v err=%v", raw, notes, err)
	}
	_, _, err = argcheck.Check(tool, argcheck.CallerFacts{}, json.RawMessage(`"abc"`))
	if err == nil || !strings.Contains(err.Message(), "实际是 string") {
		t.Fatalf("wrong type: %#v", err)
	}
}
func TestExclusiveSelector(t *testing.T) {
	tool := argcheck.Tool{Name: "selector", InputSchema: map[string]any{"type": "object", "x-oneOf": []any{[]string{"actionId"}, []string{"codename"}}, "properties": map[string]any{"actionId": map[string]any{"type": "string"}, "codename": map[string]any{"type": "string"}}}}
	for _, raw := range []string{`{}`, `{"actionId":"a","codename":"b"}`} {
		_, _, err := argcheck.Check(tool, argcheck.CallerFacts{}, json.RawMessage(raw))
		if err == nil || err.Problems[0].Issue != "one_of" {
			t.Fatalf("%s: %v", raw, err)
		}
	}

	var dossier argcheck.Tool
	for _, registered := range sessiontools.DossierTools() {
		if registered.Name == sessiontools.UpdateActionDossier {
			dossier = registered.Arguments()
			break
		}
	}
	if dossier.Name == "" {
		t.Fatal("kite_update_action_dossier is missing from the registry")
	}

	_, _, err := argcheck.Check(dossier, argcheck.CallerFacts{}, json.RawMessage(`{"actionId":"tk_x","confirmationToken":"ct_x"}`))
	if err == nil || err.Problems[0].Issue != "one_of" {
		t.Fatalf("expected one_of for mixed preview and confirmation arguments, got %+v", err)
	}
	example, _ := json.Marshal(err.Example)
	if string(example) != `{"confirmationToken":"ct_x"}` {
		t.Fatalf("confirmation example = %s", example)
	}
	if !strings.Contains(err.Message(), "确认时只带 confirmationToken，不要同时带其它字段") {
		t.Fatal(err.Message())
	}
	if _, _, retryErr := argcheck.Check(dossier, argcheck.CallerFacts{}, example); retryErr != nil {
		t.Fatalf("confirmation example failed argument checking: %s", retryErr.Message())
	}

	_, _, err = argcheck.Check(dossier, argcheck.CallerFacts{}, json.RawMessage(`{}`))
	if err == nil || err.Problems[0].Issue != "one_of" {
		t.Fatalf("expected one_of for empty arguments, got %+v", err)
	}
	example, _ = json.Marshal(err.Example)
	if string(example) != `{"actionId":"tk_example","expectedRevision":0,"ops":[{"op":"set_brief","text":"…"}]}` {
		t.Fatalf("preview example = %s", example)
	}
}
func TestSchemaRegistrationAndPublicKeywords(t *testing.T) {
	s := testTool().InputSchema
	if err := argcheck.ValidateSchema(s); err != nil {
		t.Fatal(err)
	}
	s["properties"].(map[string]any)["b_ody"] = map[string]any{"type": "string"}
	if argcheck.ValidateSchema(s) == nil {
		t.Fatal("fold collision accepted")
	}
	delete(s["properties"].(map[string]any), "b_ody")
	s["properties"].(map[string]any)["x-real-field"] = map[string]any{"type": "string", "x-aliases": []string{"field"}}
	pub := argcheck.PublicSchema(s)
	if pub["properties"].(map[string]any)["x-real-field"] == nil {
		t.Fatal("property deleted")
	}
	b, _ := json.Marshal(pub)
	if strings.Contains(string(b), "x-aliases") {
		t.Fatal(string(b))
	}
}
func TestI6ExampleValid(t *testing.T) {
	tool := testTool()
	b, _ := json.Marshal(argcheck.Example(tool))
	_, _, err := argcheck.Check(tool, argcheck.CallerFacts{}, b)
	if err != nil {
		t.Fatal(err.Message())
	}
}

func TestPublicSchemaPreservesDataAndPatternPropertyNames(t *testing.T) {
	s := map[string]any{"type": "object", "x-example": map[string]any{}, "default": map[string]any{"x-input": "kept"}, "enum": []any{map[string]any{"x-value": "kept"}}, "patternProperties": map[string]any{"x-.*": map[string]any{"type": "string", "x-aliases": []string{"old"}}}}
	pub := argcheck.PublicSchema(s)
	if pub["default"].(map[string]any)["x-input"] != "kept" {
		t.Fatal("default data changed")
	}
	if pub["enum"].([]any)[0].(map[string]any)["x-value"] != "kept" {
		t.Fatal("enum data changed")
	}
	pattern := pub["patternProperties"].(map[string]any)["x-.*"].(map[string]any)
	if pattern["type"] != "string" || pattern["x-aliases"] != nil || pub["x-example"] != nil {
		t.Fatal(pub)
	}
}

func TestIntegerNormalizationBounds(t *testing.T) {
	tool := argcheck.Tool{Name: "integer", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "integer"}}, "required": []string{"value"}}}
	for _, c := range []struct{ input, want string }{{`"3.0"`, `3`}, {`"100e-2"`, `1`}, {`1e2`, `100`}, {`18446744073709551615`, `18446744073709551615`}, {`-9223372036854775808`, `-9223372036854775808`}, {`0e99999999999999999999999`, `0`}} {
		raw, _, err := argcheck.Check(tool, argcheck.CallerFacts{}, json.RawMessage(`{"value":`+c.input+`}`))
		if err != nil || string(raw) != `{"value":`+c.want+`}` {
			t.Fatalf("%s -> %s %v", c.input, raw, err)
		}
	}
	for _, value := range []string{`1e1000000000`, `1e-1000000000`, `18446744073709551616`, `-9223372036854775809`, `1.00000000000000000001`, `"1e999999999999999999999999"`} {
		_, _, err := argcheck.Check(tool, argcheck.CallerFacts{}, json.RawMessage(`{"value":`+value+`}`))
		if err == nil || err.Problems[0].Issue != "type" {
			t.Fatalf("unrepresentable/noninteger accepted: %s", value)
		}
	}
}

func TestAdditionalPropertyValuesUseDeclaredSchema(t *testing.T) {
	tool := argcheck.Tool{Name: "map", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"values": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "integer"}}}}}
	raw, notes, err := argcheck.Check(tool, argcheck.CallerFacts{}, json.RawMessage(`{"values":{"My_Key":"3"}}`))
	if err != nil || string(raw) != `{"values":{"My_Key":3}}` || len(notes) != 1 {
		t.Fatalf("%s %v %v", raw, notes, err)
	}
}

func TestNormalizationNotesExplainScalarConversion(t *testing.T) {
	_, notes, err := argcheck.Check(testTool(), argcheck.CallerFacts{}, json.RawMessage(`{"body":"x","count":"3","kind":"progress"}`))
	if err != nil {
		t.Fatal(err.Message())
	}
	joined := strings.Join(notes, "\n")
	if !strings.Contains(joined, `count: "3" → 3`) || !strings.Contains(joined, `kind: "progress" → "note"`) {
		t.Fatal(joined)
	}
}
