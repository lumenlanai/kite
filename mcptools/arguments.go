package sessiontools

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/mcptools/argcheck"
)

func CheckToolArguments(tools []Tool, name, sessionID string, raw json.RawMessage, transport ...bool) (json.RawMessage, []string, error) {
	return CheckToolArgumentsForCaller(tools, name, argcheck.CallerFacts{SessionID: sessionID, Transport: len(transport) > 0 && transport[0]}, raw)
}

func CheckToolArgumentsForCaller(tools []Tool, name string, caller argcheck.CallerFacts, raw json.RawMessage) (json.RawMessage, []string, error) {
	if IsConsentTool(name) {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) == nil {
			for field := range fields {
				if argcheck.Fold(field) == argcheck.Fold("confirmationToken") {
					return nil, nil, errors.New("confirmation_moved")
				}
			}
		}
	}
	if use, ok := MovedMCPOp(name, raw); ok {
		return nil, nil, &MovedMCPOpError{Use: use}
	}
	for _, tool := range tools {
		if Canonical(tool.Name) == Canonical(name) {
			normalized, notes, err := argcheck.Check(tool.Arguments(), caller, raw)
			if err != nil {
				return normalized, notes, err
			}
			return normalized, notes, nil
		}
	}
	return raw, nil, nil // Unknown tools retain the existing authorization response.
}

func IsConsentTool(name string) bool {
	switch Canonical(name) {
	case Start, Close, Remove, LaunchAction, ResumeAction, GrantActionDispatch, RestartMachine, UpdateMachine,
		InstallAgent, UpdateDispatchPolicy, StartCompanion, EndAction, HandoffTask, AdoptActionMembers, GroupCreate,
		GroupUpdateMembers, AddSSHServer, UpdateSSHServer, SetSSHServerState, RemoveSSHServer, BotDelete, "kite_update_machine_settings":
		return true
	case PutActionDoc, BindActionProject, UnbindActionProject, AddActionCriteriaRefs, RemoveActionCriterionRef:
		return true
	case "kite_update_machine_purpose", "kite_delete_machine_purpose", "kite_set_machine_purposes", "kite_revoke_authorization",
		SetActionConcurrency, SetActionDefaults:
		return true
	}
	return false
}

type MovedMCPOpError struct{ Use string }

func (*MovedMCPOpError) Error() string { return "mcp_op_moved" }

// MovedMCPOp recognizes old public lifecycle requests before checking today's enum.
// compat: see T-14 in transitions.md for the retirement condition.
func MovedMCPOp(name string, raw json.RawMessage) (string, bool) {
	if name != PreviewMCPServiceChange && name != PreviewSkillChange {
		return "", false
	}
	var input struct{ Op string }
	if json.Unmarshal(raw, &input) != nil {
		return "", false
	}
	switch input.Op {
	case "enable", "disable":
		return SetPluginState, true
	case "delete":
		return UninstallPlugin, true
	default:
		return "", false
	}
}

// ArgumentSchema attaches the contract's explicit normalization declarations.
// Both discovery and checking consume this schema; extensions are removed only at serialization.
func ArgumentSchema(name string, input map[string]any) map[string]any {
	if strings.Contains(name, "memory_") {
		return input
	} // Memory definitions belong to T-MEM.
	s := copyArgumentSchema(input)
	declareNames(s)
	props, _ := s["properties"].(map[string]any)
	prop := func(key string) map[string]any { p, _ := props[key].(map[string]any); return p }
	canonical, _ := Resolve(name)
	switch canonical {
	case RequestReview:
		for name, field := range ReviewBriefSchema() {
			if description := prop(name)["description"]; description != nil {
				field.(map[string]any)["description"] = description
			}
			props[name] = field
		}
		s["required"] = []string{"question", "points"}
		s["x-example"] = reviewBriefExample()
	case "kite_get_action":
		if p := prop("action_id"); p != nil {
			delete(props, "action_id")
			props["actionId"] = p
			p["x-aliases"] = []string{"action_id", "taskId"}
			s["required"] = []string{"actionId"}
		}
	case ListMemberEvents, SetMemberEvents:
		for _, old := range []string{"task_id", "taskId"} {
			if p := prop(old); p != nil {
				delete(props, old)
				props["actionId"] = p
				p["x-aliases"] = []string{"taskId", "task_id", "action_id"}
			}
		}
		if canonical == SetMemberEvents {
			s["required"] = []string{"actionId", "events", "intervalSeconds", "stalledSeconds"}
		} else {
			prop("cursor")["x-aliases"] = []string{"after"}
			props["sessionId"] = map[string]any{"type": "string", "maxLength": 160}
		}
	case FindAction:
		prop("query")["x-aliases"] = []string{"codename"}
		prop("query")["x-publicAliases"] = []string{"codename"}
	case Content:
		prop("maxFrames")["x-aliases"] = []string{"limit"}
	case AppendActionLog:
		prop("body")["x-aliases"] = []string{"text"}
		prop("body")["x-publicAliases"] = []string{"text"}
		prop("body")["minLength"] = 1
		prop("kind")["default"] = "note"
		prop("kind")["x-valueAliases"] = map[string]any{"progress": "note"}
		props["idempotencyKey"] = map[string]any{"type": "string", "maxLength": 160, "x-aliases": []string{"idemKey"}, "description": "Explicit log keys are retained for 24 hours. Within that window the same key returns the original entry; after it expires the same key may append a new entry."}
		s["required"] = []string{"body"}
	case SubmitForReview:
		example := argcheck.SubmissionExample("report", "TOOLS")
		example["idempotencyKey"] = "review-example"
		s["x-example"] = example
	case ReadActionDoc:
		s["x-example"] = map[string]any{"actionId": "tk_example", "path": agenttext.T(agenttext.ZH, "dossier.goal_path", nil)}
	case PutActionDoc:
		s["x-transportProperties"] = map[string]any{"uploadId": map[string]any{"type": "string", "minLength": 1, "maxLength": 160}}
		prop("content")["x-aliases"] = []string{"text"}
	case BindActionProject:
		s["x-example"] = map[string]any{"actionId": "tk_example", "expectedRevision": 0, "binding": map[string]any{"projects": []any{map[string]any{"robinProjectId": "p_example", "milestoneIds": []string{"m_example"}}}}}
	case UnbindActionProject:
		s["x-example"] = map[string]any{"actionId": "tk_example", "expectedRevision": 0, "robinProjectId": "p_example"}
	case AddActionCriteriaRefs:
		s["x-example"] = map[string]any{"actionId": "tk_example", "expectedRevision": 0, "projectId": "p_example", "milestoneId": "m_example", "codes": []string{"C1"}}
	case RemoveActionCriterionRef:
		s["x-example"] = map[string]any{"actionId": "tk_example", "expectedRevision": 0, "projectId": "p_example", "milestoneId": "m_example", "code": "C1"}
	case UpdateActionDossier:
		s["x-example"] = map[string]any{"actionId": "tk_example", "expectedRevision": 0, "ops": []any{map[string]any{"op": "set_brief", "text": "…"}}}
		s["oneOf"] = []any{map[string]any{"required": []string{"confirmationToken"}}, map[string]any{"required": []string{"expectedRevision", "ops"}}}
		s["x-singleItem"] = map[string]any{"into": "ops"}
	case UpdateActionCriteriaStatus:
		s["x-singleItem"] = map[string]any{"into": "items"}
		item := prop("items")["items"].(map[string]any)
		item["properties"].(map[string]any)["id"].(map[string]any)["x-aliases"] = []string{"criterionId"}
	case RecordIntake:
		prop("source")["x-defaultFrom"] = "caller_session"
		s["x-example"] = map[string]any{"actionId": "tk_example", "text": "用户原话", "source": map[string]any{"kind": "session", "ref": "s_example"}, "idempotencyKey": "intake-example"}
	case TriageIntake:
		s["x-example"] = map[string]any{
			"actionId": "tk_example", "intakeId": "in_example", "expectedVersion": 1,
			"idempotencyKey": "triage-example", "triage": map[string]any{"state": "to_lane", "laneKey": "IMPL"},
		}
	}

	if IsConsentTool(canonical) {
		if token := prop("confirmationToken"); token != nil {
			token["deprecated"] = true
		}
		props["idempotencyKey"] = map[string]any{"type": "string", "maxLength": 160, "x-aliases": []string{"idemKey"}}
	}
	confirmation := prop("confirmationToken") != nil && prop("confirmationToken")["deprecated"] != true
	if canonical == Close && confirmation {
		s["x-guidance"] = `先用 {"sessionId":"s_example"} 预览，核对影响并获用户同意后，只用 {"confirmationToken":"预览返回的确认票"} 确认，确认时不要带 idempotencyKey；重试沿用同一张票。`
		prop("sessionId")["minLength"] = 1
		prop("confirmationToken")["minLength"] = 1
		s["oneOf"] = []any{map[string]any{"required": []string{"sessionId"}, "not": map[string]any{"required": []string{"confirmationToken"}}}, map[string]any{"required": []string{"confirmationToken"}, "not": map[string]any{"required": []string{"idempotencyKey"}}}}
		s["x-example"] = map[string]any{"sessionId": "s_example"}
	}
	// Tools with a target selector share the same exclusive selector declaration.
	// A confirmation ticket is itself a complete alternative to preview arguments.
	if canonical != ListRules && prop("actionId") != nil && prop("codename") != nil {
		alts := [][]string{{"actionId"}, {"codename"}}
		if confirmation {
			alts = append(alts, []string{"confirmationToken"})
		}
		s["x-oneOf"] = altsToAny(alts)
	}

	if confirmation {
		if required, ok := s["required"].([]string); ok && len(required) > 0 {
			if _, exists := s["x-example"]; !exists {
				s["x-example"] = argcheck.Example(argcheck.Tool{Name: name, InputSchema: s})
			}
			s["required"] = []string{}
			s["anyOf"] = []any{map[string]any{"required": []string{"confirmationToken"}}, map[string]any{"required": required}}
		}
	}
	declareIdempotency(canonical, s)
	if err := argcheck.ValidateSchema(s); err != nil {
		panic("invalid argument schema for " + name + ": " + err.Error())
	}
	return s
}
func altsToAny(alts [][]string) []any {
	out := make([]any, len(alts))
	for i, a := range alts {
		out[i] = a
	}
	return out
}
func declareNames(s map[string]any) {
	props, _ := s["properties"].(map[string]any)
	for key, v := range props {
		p, _ := v.(map[string]any)
		switch key {
		case "actionId":
			p["x-aliases"] = []string{"taskId", "task_id", "action_id"}
		case "idempotencyKey":
			p["x-aliases"] = []string{"idemKey"}
		}
		declareNames(p)
	}
	if items, ok := s["items"].(map[string]any); ok {
		declareNames(items)
	}
}
func copyArgumentSchema(s map[string]any) map[string]any {
	out := make(map[string]any, len(s))
	for k, v := range s {
		if m, ok := v.(map[string]any); ok {
			out[k] = copyArgumentSchema(m)
		} else {
			out[k] = v
		}
	}
	return out
}
func ArgumentTools(tools []Tool) []Tool {
	for i := range tools {
		tools[i].InputSchema = ArgumentSchema(tools[i].Name, tools[i].InputSchema)
		tools[i].Description = idempotencyDescription(tools[i].Description, tools[i].InputSchema)
	}
	return tools
}
func (t Tool) MarshalJSON() ([]byte, error) {
	type public Tool
	out := public(t)
	contract := ArgumentSchema(t.Name, t.InputSchema)
	out.Description = idempotencyDescription(t.Description, contract)
	out.InputSchema = argcheck.PublicSchema(contract)
	return json.Marshal(out)
}
func (t Tool) Arguments() argcheck.Tool {
	return argcheck.Tool{Name: argumentPublicName(t.Name), InputSchema: ArgumentSchema(t.Name, t.InputSchema)}
}

func argumentPublicName(name string) string {
	canonical, _ := Resolve(name)
	return canonical
}

const derivedKeyDescription = " If idempotencyKey is omitted or blank, Kite derives one for the authenticated caller, tool and normalized content: identical content within 10 minutes keeps the same key. Only a business receipt can declare a replay; proven unwritten failures can execute again using that same key. To intentionally repeat it, change the wording or supply a new explicit key. _meta.idempotency reports key, derived and replayed; replayed is set only when a business receipt returns a stored result. command_in_progress means the same content is still being processed: retry later with the same key, without dispatching a second copy."

func declareIdempotency(name string, s map[string]any) {
	props, _ := s["properties"].(map[string]any)
	if p, ok := props["idempotencyKey"].(map[string]any); ok {
		p["minLength"], p["pattern"] = 1, `\S`
	}
	token, confirmed := props["confirmationToken"].(map[string]any)
	confirmed = confirmed && token["deprecated"] != true
	// start_session also has the action-host branch, which has no confirmation
	// ticket. Only that branch uses content derivation; ticket calls never do.
	explicit := !IsConsentTool(name) && (name == RequestSecret || name == Close || name == Remove || name == EndAction || (confirmed && name != Start) || strings.Contains(name, "release_"))
	if explicit {
		s["x-idempotency"] = "explicit"
		reason := "A confirmation ticket owns this operation's idempotency; replay the same ticket. An explicit key is required wherever the preview schema requires one."
		if !confirmed {
			reason = "This ends or removes state and may be irreversible; supply your own key and keep it for retries."
		}
		if name == RequestSecret {
			reason = "Credential changes and deliveries use a user-approved request ID; keep that request or supply an explicit key for retries, rather than deriving a content key."
		}
		if strings.Contains(name, "release_") {
			reason = "This controls a release and may have irreversible effects; supply your own key and keep it for retries."
		}
		s["x-idempotencyReason"] = reason
	}
	if name == Start && confirmed {
		s["x-derivationScope"] = "action"
	}
	if confirmed {
		props["confirmationToken"].(map[string]any)["x-idempotency"] = "explicit"
	}
	if p, ok := props["idempotencyKey"].(map[string]any); ok && s["x-idempotency"] != "explicit" {
		s["x-serverDefaults"] = []string{"idempotencyKey"}
		previous, _ := p["description"].(string)
		previous = strings.ReplaceAll(previous, "必填，", "")
		if !strings.Contains(previous, derivedKeyDescription) {
			p["description"] = previous + derivedKeyDescription
		}
	}
}

func idempotencyDescription(description string, contract map[string]any) string {
	props, _ := contract["properties"].(map[string]any)
	if _, ok := props["idempotencyKey"]; !ok || contract["x-idempotency"] == "explicit" {
		return description
	}
	description = strings.ReplaceAll(description, "必须带 idempotencyKey", "可带 idempotencyKey（省略时派生）")
	description = strings.ReplaceAll(description, "带 expectedVersion 和幂等键", "带 expectedVersion；幂等键可省略")
	if !strings.Contains(description, derivedKeyDescription) {
		description += derivedKeyDescription
	}
	if contract["x-derivationScope"] == "action" && !strings.Contains(description, "Previews outside a session host request do not derive") {
		description += " Previews outside a session host request do not derive or register a key; each preview may issue a new confirmation token."
	}
	return description
}
