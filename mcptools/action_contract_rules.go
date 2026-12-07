package sessiontools

import (
	_ "embed"
	"encoding/json"
)

//go:embed action_contract_rules.json
var actionContractRulesJSON []byte

// ActionContractInstructions is shared by tool descriptions, server connection
// instructions and the public Skill renderer.
func ActionContractInstructions() string {
	var rules struct {
		Dispatch string `json:"dispatch"`
	}
	if err := json.Unmarshal(actionContractRulesJSON, &rules); err != nil {
		panic(err)
	}
	return ExpandEcoTokens(rules.Dispatch, TextOverlay{})
}
