package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// Container tool names and the confirmation fact codes used by the cloud
// computer application bridge.
const (
	containerToolList    = "kite_list_containers"
	containerToolGet     = "kite_get_container"
	containerToolCreate  = "kite_create_container"
	containerToolStart   = "kite_start_container"
	containerToolStop    = "kite_stop_container"
	containerToolRestart = "kite_restart_container"
	containerToolRename  = "kite_rename_container"
	containerToolExport  = "kite_export_container"
	containerToolRestore = "kite_restore_container"
	containerToolRemove  = "kite_remove_container"

	containerFactAgent               = "agent"
	containerFactModelSourcePlatform = "modelSourcePlatform"
	containerFactModelSourceByok     = "modelSourceByok"
	containerFactMayCharge           = "containerMayCharge"
	containerFactStartMayCharge      = "containerStartMayCharge"
	containerFactStopsConversations  = "containerStopsConversations"
	containerFactRemovesFiles        = "containerRemovesFiles"
	containerFactNewName             = "newName"
	containerFactExportLink          = "containerExportLink"
	containerFactRestoreStorage      = "containerRestoreStorage"
)

func init() {
	appWriteRegisterAll(map[string]appWrite{
		containerToolRename:  containerAppWrite(appWriteDirect),
		containerToolExport:  containerAppWrite(appWriteDirect),
		containerToolRestore: containerAppWrite(appWriteDirect),
		containerToolCreate:  containerAppWrite(appWriteCard),
		containerToolStart:   containerAppWrite(appWriteCard),
		containerToolStop:    containerAppWrite(appWriteCard),
		containerToolRestart: containerAppWrite(appWriteCard),
		containerToolRemove:  containerAppWrite(appWriteCard),
	})
}

func containerAppWrite(class appWriteClass) appWrite {
	return appWrite{class: class, run: runContainerAppWrite, card: containerAppCardFace}
}

// runContainerAppWrite hands a frozen app write to the container product with
// the owner's application bridge identity. The account token is never passed.
func runContainerAppWrite(a *App, ctx context.Context, call appWriteCall) (any, error) {
	cred, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential)
	if !ok {
		return nil, mcpFailure("request_unavailable", "")
	}
	if call.tool == containerToolRemove {
		return a.runContainerRemove(ctx, cred, call)
	}
	return a.callContainerBridge(ctx, cred, call.tool, call.args)
}

func (a *App) callContainerBridge(ctx context.Context, cred agentCredential, tool string, raw json.RawMessage) (any, error) {
	if a.containerProduct.CallTool == nil {
		return nil, mcpFailure("mcp_tool_unknown", "")
	}
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	return a.containerProduct.CallTool(ctx, ext.AgentCaller(cred), tool, raw)
}

func containerBridgeArgs(raw json.RawMessage) (map[string]json.RawMessage, error) {
	if len(raw) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil, mcpFailure("mcp_input_invalid", "")
	}
	return fields, nil
}

func containerStringArg(fields map[string]json.RawMessage, name string) string {
	encoded, found := fields[name]
	if !found {
		return ""
	}
	var value string
	if json.Unmarshal(encoded, &value) != nil {
		return ""
	}
	return value
}

// rejectContainerRemoveArgs refuses arguments meant for the console's
// just-created-empty-container cancellation flow and any confirmation ticket an
// application tries to supply itself.
func rejectContainerRemoveArgs(fields map[string]json.RawMessage) error {
	if _, found := fields["createIdempotencyKey"]; found {
		return mcpFailure("mcp_input_invalid", "createIdempotencyKey")
	}
	if _, found := fields["confirmationToken"]; found {
		return errors.New("confirmation_moved")
	}
	return nil
}

// containerCardState reads the current container once before a card is built.
// A container reported missing stops the card; any other read failure leaves the
// subject empty so the card uses its anonymous wording.
func (a *App) containerCardState(ctx context.Context, containerID string) (wire.ContainerState, string, error) {
	containerID = strings.TrimSpace(containerID)
	if containerID == "" {
		return wire.ContainerState{}, "", nil
	}
	cred, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential)
	if !ok {
		return wire.ContainerState{}, "", nil
	}
	raw, _ := json.Marshal(map[string]string{"containerId": containerID})
	result, err := a.callContainerBridge(ctx, cred, containerToolGet, raw)
	if err != nil {
		code := appCallErrorCode(err)
		if code == "not_found" || code == "container_not_found" {
			return wire.ContainerState{}, "", err
		}
		return wire.ContainerState{}, "", nil
	}
	state := containerStateFromResult(result)
	return state, strings.TrimSpace(state.Name), nil
}

func containerStateFromResult(result any) wire.ContainerState {
	raw, err := json.Marshal(result)
	if err != nil {
		return wire.ContainerState{}
	}
	var direct wire.ContainerState
	if json.Unmarshal(raw, &direct) == nil && (direct.ContainerID != "" || direct.Name != "") {
		return direct
	}
	var wrapped struct {
		Container wire.ContainerState `json:"container"`
	}
	if json.Unmarshal(raw, &wrapped) == nil && (wrapped.Container.ContainerID != "" || wrapped.Container.Name != "") {
		return wrapped.Container
	}
	return direct
}

func containerFact(code string, params map[string]string, tone string) ext.DecisionApprovalFact {
	return ext.DecisionApprovalFact{Code: code, Params: params, Tone: tone}
}

func containerAppCardFace(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
	if a.containerProduct.CallTool == nil {
		return appCardFace{}, mcpFailure("mcp_tool_unknown", "")
	}
	fields, err := containerBridgeArgs(call.args)
	if err != nil {
		return appCardFace{}, err
	}
	if call.tool == containerToolRemove {
		if err := rejectContainerRemoveArgs(fields); err != nil {
			return appCardFace{}, err
		}
	}
	switch call.tool {
	case containerToolCreate:
		agent := containerStringArg(fields, "agent")
		channel := containerStringArg(fields, "channel")
		subject := strings.TrimSpace(containerStringArg(fields, "name"))
		facts := []ext.DecisionApprovalFact{}
		if agent != "" {
			facts = append(facts, containerFact(containerFactAgent, map[string]string{"name": agent}, ""))
		}
		if channel == "byok" {
			facts = append(facts, containerFact(containerFactModelSourceByok, nil, ""))
		} else {
			facts = append(facts, containerFact(containerFactModelSourcePlatform, nil, ""))
		}
		facts = append(facts, containerFact(containerFactMayCharge, nil, "warn"))
		return appCardFace{Variant: appActionContainerCreate, Subject: subject, Facts: facts}, nil
	case containerToolStart, containerToolStop, containerToolRestart, containerToolRemove,
		containerToolRename, containerToolExport, containerToolRestore:
		states := map[string]string{
			containerToolStart:   appActionContainerStart,
			containerToolStop:    appActionContainerStop,
			containerToolRestart: appActionContainerRestart,
			containerToolRemove:  appActionContainerRemove,
			containerToolRename:  appActionContainerRename,
			containerToolExport:  appActionContainerExport,
			containerToolRestore: appActionContainerRestore,
		}
		state, subject, err := a.containerCardState(ctx, containerStringArg(fields, "containerId"))
		if err != nil {
			return appCardFace{}, err
		}
		facts := []ext.DecisionApprovalFact{}
		switch call.tool {
		case containerToolStart:
			if state.Agent != "" {
				facts = append(facts, containerFact(containerFactAgent, map[string]string{"name": state.Agent}, ""))
			}
			facts = append(facts, containerFact(containerFactStartMayCharge, nil, "warn"))
		case containerToolStop, containerToolRestart:
			facts = append(facts, containerFact(containerFactStopsConversations, nil, "warn"))
		case containerToolRemove:
			facts = append(facts, containerFact(containerFactRemovesFiles, nil, "warn"))
		case containerToolRename:
			if name := strings.TrimSpace(containerStringArg(fields, "name")); name != "" {
				facts = append(facts, containerFact(containerFactNewName, map[string]string{"name": name}, ""))
			}
		case containerToolExport:
			facts = append(facts, containerFact(containerFactExportLink, nil, "warn"))
		case containerToolRestore:
			facts = append(facts, containerFact(containerFactRestoreStorage, nil, ""))
		}
		return appCardFace{
			Variant: states[call.tool], Subject: subject, Facts: facts,
			Irreversible: call.tool == containerToolRemove,
		}, nil
	default:
		return appCardFace{}, mcpFailure(wire.AppErrToolUndeclared, "")
	}
}

// runContainerRemove takes the preview ticket after the user has approved the
// card and then confirms removal with that same ticket. The ticket stays on the
// server and is stripped from whatever the downstream returns.
func (a *App) runContainerRemove(ctx context.Context, cred agentCredential, call appWriteCall) (any, error) {
	fields, err := containerBridgeArgs(call.args)
	if err != nil {
		return nil, err
	}
	if err := rejectContainerRemoveArgs(fields); err != nil {
		return nil, err
	}
	containerID := strings.TrimSpace(containerStringArg(fields, "containerId"))
	previewArgs, _ := json.Marshal(map[string]string{"containerId": containerID})
	preview, err := a.callContainerBridge(ctx, cred, containerToolRemove, previewArgs)
	if err != nil {
		return nil, err
	}
	token := containerConfirmationToken(preview)
	if token == "" {
		return nil, mcpFailure("request_unavailable", "")
	}
	confirmArgs, _ := json.Marshal(map[string]string{"containerId": containerID, "confirmationToken": token})
	confirmed, err := a.callContainerBridge(ctx, cred, containerToolRemove, confirmArgs)
	if err != nil {
		return nil, err
	}
	return stripContainerConfirmation(confirmed), nil
}

func containerConfirmationToken(result any) string {
	raw, err := json.Marshal(result)
	if err != nil {
		return ""
	}
	var decoded any
	if json.Unmarshal(raw, &decoded) != nil {
		return ""
	}
	var walk func(any) string
	walk = func(value any) string {
		switch v := value.(type) {
		case map[string]any:
			if token, ok := v["confirmationToken"].(string); ok && token != "" {
				return token
			}
			for _, item := range v {
				if token := walk(item); token != "" {
					return token
				}
			}
		case []any:
			for _, item := range v {
				if token := walk(item); token != "" {
					return token
				}
			}
		}
		return ""
	}
	return walk(decoded)
}

func stripContainerConfirmation(result any) any {
	raw, err := json.Marshal(result)
	if err != nil {
		return result
	}
	var decoded any
	if json.Unmarshal(raw, &decoded) != nil {
		return result
	}
	var walk func(any)
	walk = func(value any) {
		switch v := value.(type) {
		case map[string]any:
			delete(v, "confirmationToken")
			for _, item := range v {
				walk(item)
			}
		case []any:
			for _, item := range v {
				walk(item)
			}
		}
	}
	walk(decoded)
	return decoded
}
