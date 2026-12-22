package argcheck

import (
	"encoding/json"
	"strings"
	"unicode"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/redact"
)

// SubmissionExample supplies the fields required by the selected review kind.
// It carries no idempotency key: a fixed one would make two different examples
// copied by the same caller conflict, while an omitted key is derived.
func SubmissionExample(kind, lane string) map[string]any {
	if lane == "" || len(lane) > 64 || strings.ContainsFunc(lane, unicode.IsControl) || !safeExampleValue(lane) {
		lane = "TOOLS"
	}
	payload := map[string]any{"question": "Please review the completed work."}
	switch kind {
	case "pr":
		payload = map[string]any{"path": "https://github.com/OWNER/REPO/pull/1"}
	case "debug_page":
		payload = map[string]any{"port": 3000, "path": "/"}
	case "ruling":
		payload = map[string]any{"question": "Which option should we use?", "lanes": []string{lane}, "object": "Implementation choice", "rulingOptions": []any{map[string]any{"label": "Option A"}, map[string]any{"label": "Option B"}}, "recommend": "1"}
	case "design", "screenshots", "report":
	default:
		kind = "report"
	}
	return map[string]any{"actionId": "tk_example", "laneKey": lane, "kind": kind, "payload": payload}
}

func applyToolExample(e *ArgError, args map[string]any) {
	switch e.Tool {
	case "kite_read_action_doc":
		for _, problem := range e.Problems {
			if problem.Issue == "unknown" && Fold(problem.Path) == "sessionid" {
				id, _ := args[problem.Path].(string)
				if strings.HasPrefix(id, "tk_") && len(id) <= 64 && safeExampleValue(id) {
					example := map[string]any{"actionId": id, "path": agenttext.T(agenttext.ZH, "dossier.goal_path", nil)}
					if path, ok := args["path"].(string); ok && path != "" && len(path) <= 255 && safeExampleValue(path) {
						example["path"] = path
					}
					e.Example = example
				}
			}
		}
	case "kite_submit_for_review":
		kind, _ := args["kind"].(string)
		lane, _ := args["laneKey"].(string)
		example := SubmissionExample(kind, lane)
		preserveActionTarget(example, args)
		if machine, ok := args["machineId"].(string); ok && len(machine) <= 160 && safeExampleValue(machine) {
			example["machineId"] = machine
		}
		if key, ok := args["idempotencyKey"].(string); ok && strings.TrimSpace(key) != "" && len(key) <= 80 && safeExampleValue(key) {
			example["idempotencyKey"] = key
		}
		payload := example["payload"].(map[string]any)
		for i := range e.Problems {
			p := &e.Problems[i]
			if p.Issue != "unknown" {
				continue
			}
			key := Fold(p.Path)
			switch key {
			case "summary":
				key = "note"
			case "rulingoptions":
				key = "rulingOptions"
			case "title", "note", "artifacts", "path", "port", "question", "context", "options", "lanes", "object", "recommend":
			default:
				continue
			}
			p.DidYouMean = "payload." + key
			if value, ok := args[p.Path].(string); ok && (key == "title" || key == "note") && len(value) <= 400 && safeExampleValue(value) {
				payload[key] = value
			}
		}
		e.Example = example
	case "kite_dispatch_lane":
		applyDispatchExample(e, args)
	}
}

func preserveActionTarget(example, args map[string]any) {
	if id, ok := args["actionId"].(string); ok && strings.HasPrefix(id, "tk_") && len(id) <= 64 && safeExampleValue(id) {
		example["actionId"] = id
	} else if name, ok := args["codename"].(string); ok && name != "" && len(name) <= 200 && safeExampleValue(name) {
		delete(example, "actionId")
		example["codename"] = name
	}
}

func applyDispatchExample(e *ArgError, args map[string]any) {
	lane := map[string]any{}
	if input, ok := args["lane"].(map[string]any); ok {
		for _, key := range []string{"laneKey", "title", "brief", "covers", "carrier"} {
			if value, exists := input[key]; exists && safeExampleValue(value) {
				lane[key] = value
			}
		}
	}
	misplaced := false
	for i := range e.Problems {
		p := &e.Problems[i]
		if p.Issue != "unknown" {
			continue
		}
		switch key := Fold(p.Path); key {
		case "title", "brief", "covers":
			if value := args[p.Path]; safeExampleValue(value) {
				lane[key] = value
			}
			p.DidYouMean = "ops[0].lane." + key
		case "lane":
			p.DidYouMean = "ops[0].lane"
		default:
			continue
		}
		misplaced = true
	}
	if !misplaced {
		return
	}
	if key, ok := args["laneKey"].(string); ok && key != "" && safeExampleValue(key) {
		lane["laneKey"] = key
	} else if key, _ := lane["laneKey"].(string); key == "" {
		lane["laneKey"] = "LANE_KEY"
	}
	if brief, ok := lane["brief"].(string); ok {
		lane["brief"] = map[string]any{"path": brief}
	}
	example := map[string]any{"actionId": "tk_example", "expectedRevision": 0, "ops": []any{map[string]any{"op": "upsert_lane", "lane": lane}}}
	preserveActionTarget(example, args)
	e.Example = example
	e.ExampleTool = "kite_update_action_dossier"
	e.Guidance = agenttext.T(agenttext.ZH, "lane.dispatch.misplaced", nil)
}

func safeExampleValue(value any) bool {
	data, err := json.Marshal(value)
	if err != nil {
		return false
	}
	_, found := redact.FindSecretForm(data)
	return !found
}
