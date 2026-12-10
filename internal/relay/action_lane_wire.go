package relay

import (
	"encoding/json"

	"github.com/lumenlanai/kite/wire"
)

// Flat carrier fields remain an output adapter for old clients (T-AN-alias).
// SQL columns are rollback mirrors only; the contract is the canonical source.
type actionLaneFields ActionLane

type actionLaneWire struct {
	actionLaneFields
	Agent      string `json:"agent,omitempty"`
	Model      string `json:"model,omitempty"`
	ModelLabel string `json:"modelLabel,omitempty"`
	Effort     string `json:"effort,omitempty"`
}

func plannedLaneCarrier(l ActionLane) LaneCarrier {
	if l.Contract != nil && l.Contract.Planned != nil {
		return *l.Contract.Planned
	}
	return LaneCarrier{}
}

func projectLaneWire(l ActionLane) actionLaneWire {
	p := plannedLaneCarrier(l)
	return actionLaneWire{actionLaneFields: actionLaneFields(l), Agent: p.Agent, Model: p.Model, ModelLabel: wire.ModelLabelOf(p.Agent, p.Model, nil), Effort: p.Effort}
}

func (l ActionLane) MarshalJSON() ([]byte, error) {
	return json.Marshal(projectLaneWire(l))
}
