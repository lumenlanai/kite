package sessiontools

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/mcptools/argcheck"
)

func TestI6AllToolExamplesPassCheck(t *testing.T) {
	tools := append(Tools(true), AgentTools()...)
	tools = append(tools, DossierTools()...)
	tools = append(tools, LoopTools(false)...)
	tools = append(tools, LoopTools(true)...)
	tools = append(tools, SecretTools(false)...)
	tools = append(tools, SecretTools(true)...)
	for _, tool := range tools {
		t.Run(tool.Name, func(t *testing.T) {
			contract := tool.Arguments()
			if err := argcheck.ValidateSchema(contract.InputSchema); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(argcheck.Example(contract))
			_, _, err := argcheck.Check(contract, argcheck.CallerFacts{SessionID: "s_example"}, raw)
			if err != nil {
				t.Fatal(err.Message())
			}
			public, _ := json.Marshal(tool)
			if strings.Contains(string(public), `"x-`) {
				t.Fatalf("extensions exposed: %s", public)
			}
		})
	}
}

func TestRulingOptionsAndGitClearPassRealArgumentCheck(t *testing.T) {
	var submit Tool
	for _, tool := range DossierTools() {
		if tool.Name == SubmitForReview {
			submit = tool
		}
	}
	if submit.Name == "" {
		t.Fatal("missing submit tool")
	}
	raw := json.RawMessage(`{"actionId":"tk_example","laneKey":"A1","kind":"ruling","payload":{"question":"怎么选","lanes":["A1"],"object":"争点","rulingOptions":[{"id":"a","label":"方案甲"},{"id":"b","label":"方案乙","detail":"证据"}],"recommend":"a"},"idempotencyKey":"ruling-test"}`)
	if _, _, err := argcheck.Check(submit.Arguments(), argcheck.CallerFacts{SessionID: "s_example"}, raw); err != nil {
		t.Fatal(err.Message())
	}
	contract := argcheck.Tool{Name: "lane", InputSchema: LaneContractSchema()}
	for _, raw := range []string{`{"git":{}}`, `{"git":{"repo":"","branch":""}}`, `{"git":{"repo":"owner/repo","branch":"feat/test"}}`} {
		if _, _, err := argcheck.Check(contract, argcheck.CallerFacts{}, json.RawMessage(raw)); err != nil {
			t.Fatal(err.Message())
		}
	}
}
