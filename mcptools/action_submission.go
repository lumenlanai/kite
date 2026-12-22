package sessiontools

import "github.com/lumenlanai/kite/kit/agenttext"

const (
	SubmitForReview  = "kite_submit_for_review"
	DecideSubmission = "kite_decide_submission"
)

func submissionTools() []Tool {
	str := func(n int) map[string]any { return map[string]any{"type": "string", "maxLength": n} }
	obj := func(p map[string]any, required ...string) map[string]any {
		if required == nil {
			required = []string{}
		}
		return map[string]any{"type": "object", "properties": p, "required": required, "additionalProperties": false}
	}
	enum := func(v ...string) map[string]any { return map[string]any{"type": "string", "enum": v} }
	payload := obj(map[string]any{"port": map[string]any{"type": "integer", "minimum": 1, "maximum": 65535}, "path": str(2000), "title": str(400), "note": str(8000), "question": str(8000), "context": str(16000), "options": map[string]any{"type": "array", "maxItems": 20, "items": str(400)}, "rulingOptions": map[string]any{"type": "array", "minItems": 2, "maxItems": 4, "items": obj(map[string]any{"id": str(16), "label": str(200), "detail": str(2000)}, "label")}, "lanes": map[string]any{"type": "array", "maxItems": 50, "items": str(64)}, "object": str(500), "recommend": str(16), "artifacts": map[string]any{"type": "array", "maxItems": 50, "items": obj(map[string]any{"kind": str(64), "ref": str(2000)}, "kind", "ref")}})
	return []Tool{
		{Name: SubmitForReview, Annotations: Mutating(), Description: agenttext.T(agenttext.ZH, "submission.tool.submit", DossierPathParams()), InputSchema: obj(map[string]any{"actionId": str(64), "codename": str(60), "laneKey": str(64), "kind": enum("debug_page", "screenshots", "design", "pr", "report", "ruling"), "payload": payload, "audience": enum("host", "user"), "machineId": str(160), "idempotencyKey": str(80)}, "laneKey", "kind", "payload", "idempotencyKey")},
		{Name: DecideSubmission, Annotations: Mutating(), Description: agenttext.T(agenttext.ZH, "submission.tool.decide", nil), InputSchema: obj(map[string]any{"actionId": str(64), "codename": str(60), "submissionId": str(64), "expectedVersion": map[string]any{"type": "integer", "minimum": 1}, "decision": enum("pass", "must_fix"), "choice": str(200), "note": str(8000), "idempotencyKey": str(80)}, "submissionId", "expectedVersion", "decision", "idempotencyKey")},
	}
}
