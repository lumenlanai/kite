package relay

import (
	"encoding/json"
)

// Flat carrier fields remain an output adapter for old clients (T-AN-alias).
// SQL columns are rollback mirrors only; the contract is the canonical source.
type actionLaneFields ActionLane

type actionLaneWire struct {
	actionLaneFields
	Agent      string `json:"agent,omitempty"`
	Model      string `json:"model,omitempty"`
	ModelLabel string `json:"modelLabel,omitempty"`
	Provider   string `json:"provider,omitempty"`
	Effort     string `json:"effort,omitempty"`
}

func plannedLaneCarrier(l ActionLane) LaneCarrier {
	if l.Contract != nil && l.Contract.Planned != nil {
		return *l.Contract.Planned
	}
	return LaneCarrier{}
}

// projectLaneWire 输出时模型一律是键：库里 0.51 之前存下的原值在这里按家规则换成键，
// 显示名取随键存下的快照（旧值没有快照时按通用命名规则补）。契约里的 planned / actual 同样处理。
func projectLaneWire(l ActionLane) actionLaneWire {
	if l.Contract != nil {
		contract := *l.Contract
		for _, slot := range []**LaneCarrier{&contract.Planned, &contract.Actual} {
			if *slot != nil {
				carrier := **slot
				scrubCarrierModel(&carrier)
				*slot = &carrier
			}
		}
		l.Contract = &contract
	}
	p := plannedLaneCarrier(l)
	return actionLaneWire{actionLaneFields: actionLaneFields(l), Agent: p.Agent, Model: p.Model, ModelLabel: p.ModelLabel, Provider: p.Provider, Effort: p.Effort}
}

func (l ActionLane) MarshalJSON() ([]byte, error) {
	return json.Marshal(projectLaneWire(l))
}
