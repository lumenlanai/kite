package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// 智能体只能开卡和读结果：移除与合并的确认、不同意都只有用户本人能做。

func isMachineIdentityTool(name string) bool {
	return sessiontools.IsMachineIdentityTool(name)
}

func machineIdentityToolWrite(name string) bool {
	return name == sessiontools.PreviewMachineRemoval || name == sessiontools.PreviewMachineMerge
}

// machineIdentityToolError 把内部错误翻成工具失败码，与网页的错误码同一套。
func machineIdentityToolError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, errMachineScopeDenied) {
		return err
	}
	_, code := machineIdentityStatus(err)
	return errors.New(code)
}

var errMachineScopeDenied = errors.New("machine_scope_denied")

func (a *App) machineIdentityToolCall(ctx context.Context, owner, credential string, machines []string, name string, raw json.RawMessage) (any, error) {
	if a.machineIdentityDB() == nil || a.decisions == nil {
		return nil, errors.New(MachineIdentityRequestUnavailable)
	}
	inScope := func(id string) bool { return len(machines) == 0 || hasScope(machines, id) }
	asker := credential
	if asker == "user" {
		asker = ""
	}
	switch name {
	case sessiontools.PreviewMachineRemoval:
		var p struct {
			MachineID string `json:"machineId"`
		}
		if jsonx.DecodeStrict(raw, &p) != nil || strings.TrimSpace(p.MachineID) == "" {
			return nil, errors.New("invalid_arguments")
		}
		id := strings.TrimSpace(p.MachineID)
		if !inScope(id) {
			return nil, errMachineScopeDenied
		}
		card, preview, err := a.openMachineRemovalCard(ctx, owner, asker, "", id)
		if err != nil {
			return nil, machineIdentityToolError(err)
		}
		return map[string]any{"status": "needs_user_decision", "decisionId": card.ID, "preview": preview}, nil
	case sessiontools.PreviewMachineMerge:
		var p struct {
			From string `json:"from"`
			Into string `json:"into"`
		}
		if jsonx.DecodeStrict(raw, &p) != nil || strings.TrimSpace(p.From) == "" || strings.TrimSpace(p.Into) == "" {
			return nil, errors.New("invalid_arguments")
		}
		from, into := strings.TrimSpace(p.From), strings.TrimSpace(p.Into)
		if !inScope(from) || !inScope(into) {
			return nil, errMachineScopeDenied
		}
		card, preview, err := a.openMachineMergeCard(ctx, owner, asker, "", from, into)
		if err != nil {
			return nil, machineIdentityToolError(err)
		}
		return map[string]any{"status": "needs_user_decision", "decisionId": card.ID, "preview": preview}, nil
	case sessiontools.GetMachineRemoval, sessiontools.GetMachineMerge:
		var p struct {
			DecisionID string `json:"decisionId"`
		}
		if jsonx.DecodeStrict(raw, &p) != nil || strings.TrimSpace(p.DecisionID) == "" {
			return nil, errors.New("invalid_arguments")
		}
		prefix := "mr_"
		if name == sessiontools.GetMachineMerge {
			prefix = "mg_"
		}
		return a.machineIdentityCardResult(ctx, owner, strings.TrimSpace(p.DecisionID), prefix, inScope)
	}
	return nil, errors.New("unknown_tool")
}

// machineIdentityCardResult 读一张移除 / 合并卡的现状与结果。别人的卡、不在凭据范围内的卡一律当不存在。
func (a *App) machineIdentityCardResult(ctx context.Context, owner, id, prefix string, inScope func(string) bool) (any, error) {
	if !strings.HasPrefix(id, prefix) {
		return nil, errors.New(MachineIdentityInvalidConfirmation)
	}
	card, found, err := a.decisions.GetDecision(ctx, owner, id)
	if err != nil {
		return nil, errors.New(MachineIdentityRequestUnavailable)
	}
	if !found || (card.MachineID != "" && !inScope(card.MachineID)) {
		return nil, errors.New(MachineIdentityInvalidConfirmation)
	}
	out := map[string]any{"decisionId": card.ID, "status": card.Status}
	switch card.Status {
	case decisionPending:
		out["outcome"] = "waiting_for_user"
	case decisionAnswered:
		if machineCardRejected(card) {
			out["outcome"] = "rejected"
		} else {
			out["outcome"] = "executed"
			var result json.RawMessage
			if json.Valid([]byte(card.Answer)) {
				result = json.RawMessage(card.Answer)
				out["result"] = result
			}
		}
	case decisionExpired:
		out["outcome"] = "expired"
	case decisionWithdrawn:
		out["outcome"] = "withdrawn"
	}
	return out, nil
}
