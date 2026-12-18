package sessiontools

import (
	"encoding/json"
	"slices"

	"github.com/lumenlanai/kite/mcptools/argcheck"
	"github.com/lumenlanai/kite/wire"
)

// ReviewBriefSchema declares the fields common to both request_review tools.
func ReviewBriefSchema() map[string]any {
	trimmed := func(minLength, maxLength int) map[string]any {
		return map[string]any{
			"type": "string", "minLength": minLength, "maxLength": maxLength, "x-trimLength": true,
		}
	}
	return map[string]any{
		"question": trimmed(6, 80),
		"context":  trimmed(0, 600),
		"options":  map[string]any{"type": "array", "maxItems": 6, "items": trimmed(0, 40)},
		"points": map[string]any{
			"type": "array", "minItems": 1, "maxItems": 4,
			"items": map[string]any{
				"type": "object", "additionalProperties": false,
				"required": []string{"point", "recommend", "basis"},
				"properties": map[string]any{
					"point": trimmed(4, 60), "recommend": trimmed(1, 40),
					"basis": map[string]any{"type": "array", "minItems": 1, "maxItems": 3, "items": trimmed(4, 80)},
				},
			},
		},
	}
}

func reviewBriefExample() map[string]any {
	return map[string]any{
		"question": "Should we enable the new notifications now?",
		"points": []wire.ReviewPoint{{
			Point: "When to enable notifications", Recommend: "Enable now",
			Basis: []string{"The new version passed testing", "Enabling now notifies everyone"},
		}},
		"context": "Waiting keeps the current settings.",
	}
}

// CheckReviewBrief checks the shared fields and the relationship between options and points.
func CheckReviewBrief(raw json.RawMessage) *argcheck.ArgError {
	tool := argcheck.Tool{Name: RequestReview, InputSchema: map[string]any{
		"type": "object", "properties": ReviewBriefSchema(),
		"required": []string{"question", "points"}, "x-example": reviewBriefExample(),
	}}
	checked, _, err := argcheck.Check(tool, argcheck.CallerFacts{}, raw)
	if err != nil {
		return err
	}
	var input struct {
		Points  []wire.ReviewPoint `json:"points"`
		Options []string           `json:"options"`
	}
	if json.Unmarshal(checked, &input) != nil {
		return argcheck.NewError(tool, argcheck.Problem{Path: "$", Issue: "type", Expected: "object"})
	}
	if input.Options == nil {
		return nil
	}
	if len(input.Points) != 1 {
		return argcheck.NewError(tool, argcheck.Problem{Path: "options", Issue: "not_allowed"})
	}
	if !slices.Contains(input.Options, input.Points[0].Recommend) {
		return argcheck.NewError(tool, argcheck.Problem{Path: "points[0].recommend", Issue: "not_in_options"})
	}
	return nil
}
