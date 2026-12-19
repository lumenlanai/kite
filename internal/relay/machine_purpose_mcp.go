package relay

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sort"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// 设备用途标签对应的智能体工具（名字按生态约定 kite_*）。与网页走同一份服务端状态：
// 调的是 machine_purpose_api.go 里网页处理函数共用的 App 方法，owner 校验、锁、审计、广播只有一份。
//
// 智能体不能给自己放权：让一台不能派活的电脑变得能派活（关掉某个用途的「不派活」、给电脑摘掉它的「不派活」用途）
// 回 needs_user_confirmation_in_web，请用户在网页「设备」页自己改。收紧类改动（打开「不派活」、删除用途）先预览、
// 用户同意后凭确认票执行，确认幂等。
const (
	wbListMachinePurposes  = "kite_list_machine_purposes"
	wbCreateMachinePurpose = "kite_create_machine_purpose"
	wbUpdateMachinePurpose = "kite_update_machine_purpose"
	wbDeleteMachinePurpose = "kite_delete_machine_purpose"
	wbSetMachinePurposes   = "kite_set_machine_purposes"
)

func isPurposeTool(name string) bool {
	return sessiontools.IsPurposeTool(name)
}

func purposeToolWrite(name string) bool { return isPurposeTool(name) && name != wbListMachinePurposes }

func machinePurposeTools() []sessiontools.Tool {
	str := map[string]any{"type": "string"}
	tool := func(name, desc string, readOnly bool, props map[string]any) sessiontools.Tool {
		return sessiontools.Tool{Annotations: &sessiontools.ToolAnnotations{ReadOnlyHint: readOnly}, Name: name, Description: desc, InputSchema: map[string]any{"type": "object", "properties": props, "additionalProperties": false}}
	}
	boolean := map[string]any{"type": "boolean"}
	return []sessiontools.Tool{
		tool(wbListMachinePurposes, "List the account's computer purposes (labels such as development computer, environment computer, production computer, or ones the user created) with, for each, whether it is a built-in one (preset: dev / env / prod, which cannot be deleted or renamed), its do-not-dispatch switch (noDispatch: when on, no new sessions or dispatched work start on any computer that has this purpose; remote commands are unaffected) and the computers that use it. A computer can have several purposes and one do-not-dispatch purpose is enough to stop dispatching to it; a computer with no purpose can be dispatched to. Read only.", true, map[string]any{}),
		tool(wbCreateMachinePurpose, "Create a purpose label (name up to 32 characters, unique within the account; 'all' and 'none' are reserved). noDispatch defaults to false. It applies to no computer until set_machine_purposes uses it.", false, map[string]any{"name": str, "noDispatch": boolean}),
		tool(wbUpdateMachinePurpose, agenttext.T(agenttext.ZH, "tool.machine_purpose.update", nil), false, map[string]any{"purposeId": str, "name": str, "noDispatch": boolean, "confirmationToken": str}),
		tool(wbDeleteMachinePurpose, "Delete a purpose and remove it from every computer that has it. The call puts it to the user as a card listing the computers affected and the ones that become dispatchable when the deleted purpose was their only do-not-dispatch one, and replies with decisionId; the result arrives in your conversation, and get_decision also shows it. After the user agrees it is deleted once (an already deleted purpose counts as done). Built-in purposes cannot be deleted: purpose_preset_locked, no preview.", false, map[string]any{"purposeId": str, "confirmationToken": str}),
		tool(wbSetMachinePurposes, agenttext.T(agenttext.ZH, "tool.machine_purpose.set", nil), false, map[string]any{"machineId": str, "purposeIds": map[string]any{"type": "array", "maxItems": 50, "items": str}, "confirmationToken": str}),
	}
}

type purposeToolArgs struct {
	PurposeID  string    `json:"purposeId,omitempty"`
	Name       *string   `json:"name,omitempty"`
	NoDispatch *bool     `json:"noDispatch,omitempty"`
	MachineID  string    `json:"machineId,omitempty"`
	PurposeIDs *[]string `json:"purposeIds,omitempty"`
}

// purposeToolError 把用途操作的内部错误翻成工具错误码（和 HTTP 同一套码）。
func purposeToolError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errPurposeNotFound), errors.Is(err, errPurposePresetLocked), errors.Is(err, errPurposeNameTaken),
		errors.Is(err, errPurposePreviewStale), errors.Is(err, errMachineNotFound), errors.Is(err, errMachineNotOwned):
		return err
	case errors.Is(err, errPurposeInvalidName), errors.Is(err, errInvalidArguments):
		return errors.New("invalid_arguments")
	}
	return errors.New("request_unavailable")
}

// purposeNeedsWeb 是「放权类改动请用户自己在网页上做」的拒绝。
func purposeNeedsWeb(machineIDs ...string) error {
	link := "/devices"
	if len(machineIDs) == 1 {
		link += "?machine=" + machineIDs[0]
	}
	return hintedError{code: needsUserConfirmationInWeb,
		hint: "这项改动会让原本不派活的电脑重新能被派活，属于放宽权限，请你在云鸢「设备」页亲自修改：" + link + "。请把这句话和链接转告用户；不要重试，也不要换别的工具绕开。"}
}

func (a *App) purposeToolCall(ctx context.Context, owner, credential string, machines []string, name string, raw json.RawMessage) (any, error) {
	caller, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential)
	if !ok {
		caller = agentCredential{Owner: owner, ID: "user:" + owner}
	}
	var input consentInput
	var id string
	if sessiontools.IsConsentTool(name) {
		var err error
		input, err = a.consentToolInput(ctx, caller, name, raw)
		if err != nil {
			return nil, err
		}
		cardID, replay, err := a.lookupConsent(ctx, caller, approvalMachinePurpose, input)
		if err != nil || replay != nil {
			return replay, err
		}
		id, raw = cardID, input.Raw
	}
	var args purposeToolArgs
	if jsonx.DecodeStrict(raw, &args) != nil {
		return nil, errors.New("invalid_arguments")
	}
	// 用途是账号级的：带机器范围的凭据只能读自己范围内的电脑，不能改账号级的用途表。
	if purposeToolWrite(name) && name != wbSetMachinePurposes && len(machines) > 0 {
		return nil, errors.New("machine_scope_denied")
	}
	// 设置某台电脑的用途：凭据只能碰自己范围内的电脑（范围既在参数里，也在 ctx 里，两处都认）。
	if name == wbSetMachinePurposes && len(machines) > 0 && args.MachineID != "" && !hasScope(machines, args.MachineID) {
		return nil, errors.New("machine_scope_denied")
	}
	origin := workbenchOrigin(ctx, credential)
	switch name {
	case wbListMachinePurposes:
		items, err := a.listMachinePurposes(owner)
		if err != nil {
			return nil, purposeToolError(err)
		}
		rows := make([]map[string]any, 0, len(items))
		for _, it := range items {
			ids := make([]string, 0, len(it.MachineIDs))
			for _, id := range it.MachineIDs {
				if len(machines) == 0 || hasScope(machines, id) {
					ids = append(ids, id)
				}
			}
			rows = append(rows, map[string]any{"id": it.ID, "name": it.Name, "preset": it.Preset, "noDispatch": it.NoDispatch, "machines": a.purposeMachineRefs(ids)})
		}
		return map[string]any{"purposes": rows}, nil
	case wbCreateMachinePurpose:
		if args.Name == nil {
			return nil, errors.New("invalid_arguments")
		}
		noDispatch := args.NoDispatch != nil && *args.NoDispatch
		p, err := a.createMachinePurpose(owner, owner, *args.Name, noDispatch, origin)
		if err != nil {
			return nil, purposeToolError(err)
		}
		return map[string]any{"status": "created", "purpose": p}, nil
	case wbUpdateMachinePurpose:
		return a.purposeToolUpdate(ctx, caller, id, input, origin, args)
	case wbDeleteMachinePurpose:
		return a.purposeToolDelete(ctx, caller, id, input, origin, args)
	case wbSetMachinePurposes:
		return a.purposeToolSetMachine(ctx, caller, id, input, origin, args)
	}
	return nil, errors.New("unknown_tool")
}

// runningWork 列出一组电脑上正在跑的会话数与涉及的行动，预览里让用户看清「停用后谁受影响」。
func (a *App) runningWork(machineIDs []string) map[string]any {
	sessions := 0
	actions := map[string]bool{}
	for _, m := range machineIDs {
		for _, sid := range a.sessions.RunningByMachine(m) {
			sessions++
			if s, ok := a.sessions.Get(sid); ok {
				if s.TaskID != "" {
					actions[s.TaskID] = true
				}
				if s.ActionProjectID != "" {
					actions[s.ActionProjectID] = true
				}
			}
		}
	}
	ids := make([]string, 0, len(actions))
	for id := range actions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return map[string]any{"runningSessions": sessions, "actionIds": ids}
}

func (a *App) purposeToolUpdate(ctx context.Context, caller agentCredential, id string, input consentInput, origin auditOrigin, args purposeToolArgs) (any, error) {
	owner := caller.Owner
	if args.PurposeID == "" || len(args.PurposeID) > 64 || (args.Name == nil && args.NoDispatch == nil) {
		return nil, errors.New("invalid_arguments")
	}
	snap, err := a.purposes.snapshot(owner)
	if err != nil {
		return nil, purposeToolError(err)
	}
	cur, ok := snap.byID[args.PurposeID]
	if !ok {
		return nil, errPurposeNotFound
	}
	if args.Name != nil && *args.Name != cur.Name && cur.Preset != "" {
		return nil, errPurposePresetLocked
	}
	machines := snap.machinesOf(cur.ID)
	switch {
	case args.NoDispatch != nil && cur.NoDispatch && !*args.NoDispatch:
		return nil, purposeNeedsWeb(machines...)
	case args.NoDispatch != nil && !cur.NoDispatch && *args.NoDispatch:
		basis, err := a.machinePurposeApprovalBasis(owner, args)
		if err != nil {
			return nil, err
		}
		preview := map[string]any{
			"purpose": cur, "affectedMachines": a.purposeMachineRefs(machines), "running": a.runningWork(machines),
			"effect": "New sessions and dispatched work can no longer start on these computers while this purpose is on. Sessions already running and remote commands are unaffected.",
		}
		return a.requestMachinePurposeApproval(ctx, caller, id, input,
			frozenMachinePurpose{Variant: "update", Args: args, Basis: basis}, cur.Name, machines, preview)
	}
	// 只改名字，或开关没变：直接做（幂等）。
	p, err := a.updateMachinePurpose(owner, owner, cur.ID, args.Name, nil, origin)
	if err != nil {
		return nil, purposeToolError(err)
	}
	return map[string]any{"status": "updated", "purpose": p}, nil
}

func (a *App) purposeToolDelete(ctx context.Context, caller agentCredential, id string, input consentInput, origin auditOrigin, args purposeToolArgs) (any, error) {
	owner := caller.Owner
	if args.PurposeID == "" || len(args.PurposeID) > 64 {
		return nil, errors.New("invalid_arguments")
	}
	pv, err := a.previewDeleteMachinePurpose(owner, args.PurposeID)
	if err != nil {
		return nil, purposeToolError(err)
	}
	basis, err := a.machinePurposeApprovalBasis(owner, args)
	if err != nil {
		return nil, err
	}
	return a.requestMachinePurposeApproval(ctx, caller, id, input,
		frozenMachinePurpose{Variant: "delete", Args: args, Basis: basis, DeleteBasis: pv.Ticket},
		pv.Purpose.Name, nil, map[string]any{
			"purpose": pv.Purpose, "affectedMachines": pv.AffectedMachines, "becomesDispatchable": pv.BecomesDispatchable,
			"effect": "The purpose is removed from every computer that has it. Computers whose only do-not-dispatch purpose this was can be dispatched to again.",
		})
}

func (a *App) purposeToolSetMachine(ctx context.Context, caller agentCredential, id string, input consentInput, origin auditOrigin, args purposeToolArgs) (any, error) {
	owner := caller.Owner
	if args.MachineID == "" || len(args.MachineID) > 128 || args.PurposeIDs == nil || len(*args.PurposeIDs) > 50 {
		return nil, errors.New("invalid_arguments")
	}
	m, err := a.ownedMachine(owner, args.MachineID)
	if err != nil {
		return nil, err
	}
	if !machineInCredentialScope(ctx, m.ID) {
		return nil, errors.New("machine_scope_denied")
	}
	snap, err := a.purposes.snapshot(owner)
	if err != nil {
		return nil, purposeToolError(err)
	}
	next := make([]MachinePurpose, 0, len(*args.PurposeIDs))
	for _, id := range *args.PurposeIDs {
		p, ok := snap.byID[id]
		if !ok {
			return nil, errPurposeNotFound
		}
		next = append(next, p)
	}
	cur := snap.forMachine(m.ID)
	nextDispatchable := purposesDispatchable(next)
	switch {
	case !purposesDispatchable(cur) && nextDispatchable:
		return nil, purposeNeedsWeb(m.ID)
	case purposesDispatchable(cur) && !nextDispatchable:
		basis, err := a.machinePurposeApprovalBasis(owner, args)
		if err != nil {
			return nil, err
		}
		return a.requestMachinePurposeApproval(ctx, caller, id, input,
			frozenMachinePurpose{Variant: "set", Args: args, Basis: basis, PurposeMachines: snap.purposeMachineSets(m.ID, *args.PurposeIDs)}, machineName(m), []string{m.ID},
			map[string]any{
				"machine": map[string]any{"id": m.ID, "name": machineName(m)}, "from": cur, "to": next, "running": a.runningWork([]string{m.ID}),
				"effect": "New sessions and dispatched work can no longer start on this computer. Sessions already running and remote commands are unaffected.",
			})
	}
	ps, err := a.setMachinePurposes(owner, owner, m.ID, *args.PurposeIDs, origin)
	if err != nil {
		return nil, purposeToolError(err)
	}
	return map[string]any{"status": "updated", "machineId": m.ID, "purposes": ps, "dispatchable": purposesDispatchable(ps)}, nil
}

const approvalMachinePurpose = "machine_purpose"

type frozenMachinePurpose struct {
	Variant     string          `json:"variant"`
	Args        purposeToolArgs `json:"args"`
	Basis       string          `json:"basis"`
	DeleteBasis string          `json:"deleteBasis,omitempty"`
	// PurposeMachines：set 发卡时，这台电脑改前改后涉及的每个用途此刻挂着的电脑（排序后）；执行前重算比对。
	PurposeMachines map[string][]string `json:"purposeMachines,omitempty"`
}

func (s *purposeSnapshot) purposeMachineSets(machineID string, next []string) map[string][]string {
	out := map[string][]string{}
	ids := slices.Clone(next)
	for _, p := range s.forMachine(machineID) {
		ids = append(ids, p.ID)
	}
	for _, id := range ids {
		machines := slices.Clone(s.machinesOf(id))
		slices.Sort(machines)
		out[id] = append([]string{}, machines...)
	}
	return out
}

func (a *App) machinePurposeApprovalBasis(owner string, args purposeToolArgs) (string, error) {
	snap, err := a.purposes.snapshot(owner)
	if err != nil {
		return "", purposeToolError(err)
	}
	if args.MachineID != "" {
		current := snap.forMachine(args.MachineID)
		var next []MachinePurpose
		for _, id := range *args.PurposeIDs {
			p, ok := snap.byID[id]
			if !ok {
				return "", errPurposePreviewStale
			}
			next = append(next, p)
		}
		return digest.JSON([][]MachinePurpose{current, next}), nil
	}
	purpose, ok := snap.byID[args.PurposeID]
	if !ok {
		return "", errPurposePreviewStale
	}
	affected := map[string][]MachinePurpose{}
	for _, machine := range snap.machinesOf(purpose.ID) {
		affected[machine] = snap.forMachine(machine)
	}
	return digest.JSON(struct {
		Purpose  MachinePurpose
		Affected map[string][]MachinePurpose
	}{purpose, affected}), nil
}

func (a *App) requestMachinePurposeApproval(ctx context.Context, c agentCredential, id string, input consentInput,
	frozen frozenMachinePurpose, subject string, machines []string, preview map[string]any) (any, error) {
	ap := actionApproval{Kind: approvalMachinePurpose, Payload: actionApprovalPayload{
		Kind: approvalMachinePurpose, Subject: subject, Variant: frozen.Variant, MachineIDs: machines,
	}}
	return a.createConsent(ctx, c, id, input, ap, frozen, preview, approvalAsk(approvalMachinePurpose, frozen.Variant, agenttext.P{"name": subject}), "")
}

func (a *App) executeMachinePurposeApproval(ctx context.Context, d AgentDecision, ap actionApproval) actionApprovalOutcome {
	frozen, err := decodeFrozenApproval[frozenMachinePurpose](ap)
	if err != nil {
		return approvalFailure(err)
	}
	args := frozen.Args
	basis, err := a.machinePurposeApprovalBasis(d.Owner, args)
	if err != nil {
		return approvalFailure(err)
	}
	if basis != frozen.Basis {
		return approvalFailure(errPurposePreviewStale)
	}
	if frozen.PurposeMachines != nil {
		snap, err := a.purposes.snapshot(d.Owner)
		if err != nil {
			return approvalFailure(purposeToolError(err))
		}
		if !maps.EqualFunc(snap.purposeMachineSets(args.MachineID, *args.PurposeIDs), frozen.PurposeMachines, slices.Equal[[]string]) {
			return actionApprovalOutcome{Status: "failed", Code: "preview_stale", Cause: "purpose_machines_changed"}
		}
	}
	origin := workbenchOrigin(ctx, ap.Payload.Initiator.ID)
	switch frozen.Variant {
	case "update":
		_, err = a.updateMachinePurpose(d.Owner, d.Owner, args.PurposeID, args.Name, args.NoDispatch, origin)
	case "delete":
		_, err = a.deleteMachinePurpose(d.Owner, d.Owner, args.PurposeID, frozen.DeleteBasis, origin)
	case "set":
		_, err = a.setMachinePurposes(d.Owner, d.Owner, args.MachineID, *args.PurposeIDs, origin)
	default:
		err = errInvalidArguments
	}
	if err != nil {
		return approvalFailure(purposeToolError(err))
	}
	return actionApprovalOutcome{Status: "applied"}
}

func (a *App) reconcileMachinePurposeApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	frozen, err := decodeFrozenApproval[frozenMachinePurpose](ap)
	if err != nil {
		return approvalFailure(err), true
	}
	snap, err := a.purposes.snapshot(d.Owner)
	if err != nil {
		return actionApprovalOutcome{}, false
	}
	args := frozen.Args
	purpose, exists := snap.byID[args.PurposeID]
	var equal bool
	switch frozen.Variant {
	case "delete":
		equal = !exists
	case "update":
		equal = exists && (args.Name == nil || *args.Name == purpose.Name) && (args.NoDispatch == nil || *args.NoDispatch == purpose.NoDispatch)
	case "set":
		var actual []string
		for _, purpose := range snap.forMachine(args.MachineID) {
			actual = append(actual, purpose.ID)
		}
		expected := slices.Clone(*args.PurposeIDs)
		slices.Sort(actual)
		slices.Sort(expected)
		equal = slices.Equal(actual, expected)
	}
	if equal {
		return actionApprovalOutcome{Status: "applied"}, true
	}
	return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
}
