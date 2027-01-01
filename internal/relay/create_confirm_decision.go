package relay

import "github.com/lumenlanai/kite/ext"

const decisionKindCreateConfirm = ext.DecisionKindCreateConfirm

func createConfirmViews(items []ext.CreationConfirmation, asker string) []decisionView {
	out := make([]decisionView, 0, len(items))
	for _, item := range items {
		item := item
		out = append(out, decisionView{ID: "cfm_" + item.Ref, Kind: decisionKindCreateConfirm, Status: decisionPending, Asker: decisionAsker{Kind: "agent", Name: asker}, CreatedAt: item.CreatedAt, ExpiresAt: &item.ExpiresAt, CreateConfirm: &item, WebEntry: new(false)})
	}
	return out
}
