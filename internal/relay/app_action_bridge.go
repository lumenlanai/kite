package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// Application bridges for action_manage and action_files_manage. The tool
// handlers stay the single implementation; the bridge only registers how each
// write is confirmed and the face its application card shows.

func init() {
	appWriteRegisterAll(map[string]appWrite{
		// action_manage: direct writes
		sessiontools.CreateActionDraft:      {class: appWriteDirect, run: appActionManageRun, card: appActionDraftCard},
		sessiontools.RenameAction:           {class: appWriteDirect, run: appActionManageRun, card: appActionRenameCard},
		sessiontools.SetActionTodoState:     {class: appWriteDirect, run: appActionManageRun, card: appActionTodoStateCard},
		sessiontools.ReplyActionTodo:        {class: appWriteDirect, run: appActionManageRun, card: appActionTodoReplyCard},
		sessiontools.AddActionDependency:    {class: appWriteDirect, run: appActionManageRun, card: appActionDependencyCard},
		sessiontools.RemoveActionDependency: {class: appWriteDirect, run: appActionManageRun, card: appActionDependencyCard},
		// action_manage: tool-own cards
		sessiontools.LaunchAction:         {class: appWriteOwnCard, run: appActionManageRun, card: appActionStartCard},
		sessiontools.ResumeAction:         {class: appWriteOwnCard, run: appActionManageRun, card: appActionStartCard},
		sessiontools.EndAction:            {class: appWriteOwnCard, run: appActionManageRun, card: appActionEndCard},
		sessiontools.UpdateActionDossier:  {class: appWriteOwnCard, run: appActionManageRun, card: appActionUpdateDossierCard},
		sessiontools.SetActionConcurrency: {class: appWriteOwnCard, run: appActionManageRun, card: appActionLimitsCard},
		sessiontools.SetActionDefaults:    {class: appWriteOwnCard, run: appActionManageRun, card: appActionDefaultsCard},
		// action_manage: pending decisions filed by the tool
		sessiontools.ProposeActionCriteriaChange: {class: appWriteOwnAsk, run: appActionManageRun},
		sessiontools.RequestActionCriterionDrop:  {class: appWriteOwnAsk, run: appActionManageRun},
		sessiontools.RequestActionForceEnd:       {class: appWriteOwnAsk, run: appActionManageRun},
		// action_files_manage
		"kite_restore_storage_items":         {class: appWriteDirect, run: appActionFilesRun, card: appActionFileRestoreCard},
		sessiontools.PutActionDoc:            {class: appWriteOwnCard, run: appActionFilesRun, card: appActionFilePutCard},
		"kite_preview_storage_cleanup":       {class: appWriteOwnAsk, run: appActionFilesRun},
		sessiontools.RequestDossierExpansion: {class: appWriteOwnAsk, run: appActionFilesRun},
	})
}

func appBridgeCredential(ctx context.Context) (agentCredential, error) {
	c, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential)
	if !ok {
		return agentCredential{}, errors.New("request_unavailable")
	}
	return c, nil
}

func appActionManageRun(a *App, ctx context.Context, call appWriteCall) (any, error) {
	cred, err := appBridgeCredential(ctx)
	if err != nil {
		return nil, err
	}
	switch call.tool {
	case sessiontools.EndAction:
		return a.agentEndActionTool(ctx, cred, call.args)
	case sessiontools.SetActionConcurrency:
		return a.agentSetActionConcurrency(ctx, cred, call.args)
	case sessiontools.SetActionDefaults:
		return a.agentSetActionDefaults(ctx, cred, call.args)
	default:
		return a.agentDossierDispatch(ctx, cred, call.tool, call.args)
	}
}

func appActionFilesRun(a *App, ctx context.Context, call appWriteCall) (any, error) {
	cred, err := appBridgeCredential(ctx)
	if err != nil {
		return nil, err
	}
	switch call.tool {
	case "kite_restore_storage_items", "kite_preview_storage_cleanup":
		return a.agentStorageTool(ctx, cred, call.tool, call.args)
	default:
		return a.agentDossierDispatch(ctx, cred, call.tool, call.args)
	}
}

func appCardTaskSubject(ctx context.Context, a *App, actor string, target dossierTarget, plain bool) (string, error) {
	var task AgentTask
	var err error
	if plain {
		task, err = a.resolveRenameTask(ctx, actor, target)
	} else {
		task, err = a.resolveDossierTask(ctx, actor, target)
	}
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(task.Title) != "" {
		return task.Title, nil
	}
	return task.Codename, nil
}

func appCardFirstLine(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}

func appActionDraftCard(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
	var p struct {
		Codename string `json:"codename"`
		Brief    string `json:"brief"`
		Goal     string `json:"goal"`
	}
	if json.Unmarshal(call.args, &p) != nil {
		return appCardFace{}, errInvalidArguments
	}
	face := appCardFace{Variant: appActionActionDraft, Subject: strings.TrimSpace(p.Codename)}
	if line := appCardFirstLine(p.Goal); line != "" {
		face.Facts = []ext.DecisionApprovalFact{{Code: "goal", Params: map[string]string{"text": line}}}
	}
	return face, nil
}

func appActionRenameCard(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
	var p renameActionArgs
	if json.Unmarshal(call.args, &p) != nil {
		return appCardFace{}, errInvalidArguments
	}
	subject, err := appCardTaskSubject(ctx, a, call.actor, p.dossierTarget, true)
	if err != nil {
		return appCardFace{}, err
	}
	return appCardFace{Variant: appActionActionRename, Subject: subject}, nil
}

func appActionTodoCard(a *App, ctx context.Context, call appWriteCall, variant string) (appCardFace, error) {
	var p struct {
		dossierTarget
	}
	if json.Unmarshal(call.args, &p) != nil {
		return appCardFace{}, errInvalidArguments
	}
	subject, err := appCardTaskSubject(ctx, a, call.actor, p.dossierTarget, false)
	if err != nil {
		return appCardFace{}, err
	}
	return appCardFace{Variant: variant, Subject: subject}, nil
}

func appActionTodoStateCard(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
	return appActionTodoCard(a, ctx, call, appActionTodoState)
}

func appActionTodoReplyCard(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
	return appActionTodoCard(a, ctx, call, appActionTodoReply)
}

func appActionDependencyCard(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
	var p struct {
		dossierTarget
	}
	if json.Unmarshal(call.args, &p) != nil {
		return appCardFace{}, errInvalidArguments
	}
	subject, err := appCardTaskSubject(ctx, a, call.actor, p.dossierTarget, false)
	if err != nil {
		return appCardFace{}, err
	}
	variant := appActionDependencyAdd
	if call.tool == sessiontools.RemoveActionDependency {
		variant = appActionDependencyRemove
	}
	return appCardFace{Variant: variant, Subject: subject}, nil
}

func appActionStartCard(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
	var p startActionArgs
	if json.Unmarshal(call.args, &p) != nil {
		return appCardFace{}, errInvalidArguments
	}
	subject, err := appCardTaskSubject(ctx, a, call.actor, p.dossierTarget, false)
	if err != nil {
		return appCardFace{}, err
	}
	return appCardFace{Variant: appActionActionUpdate, Subject: subject}, nil
}

func appActionEndCard(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
	var p struct {
		ActionID string `json:"actionId"`
	}
	if json.Unmarshal(call.args, &p) != nil {
		return appCardFace{}, errInvalidArguments
	}
	subject, err := appCardTaskSubject(ctx, a, call.actor, dossierTarget{ActionID: p.ActionID}, true)
	if err != nil {
		return appCardFace{}, err
	}
	return appCardFace{Variant: appActionActionUpdate, Subject: subject}, nil
}

func appActionUpdateDossierCard(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
	var p updateDossierArgs
	if json.Unmarshal(call.args, &p) != nil {
		return appCardFace{}, errInvalidArguments
	}
	subject, err := appCardTaskSubject(ctx, a, call.actor, p.dossierTarget, false)
	if err != nil {
		return appCardFace{}, err
	}
	return appCardFace{Variant: appActionActionUpdate, Subject: subject}, nil
}

func appActionLimitsCard(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
	var p struct {
		ActionID      string `json:"actionId"`
		MaxConcurrent int    `json:"maxConcurrent"`
	}
	if json.Unmarshal(call.args, &p) != nil {
		return appCardFace{}, errInvalidArguments
	}
	subject, err := appCardTaskSubject(ctx, a, call.actor, dossierTarget{ActionID: p.ActionID}, false)
	if err != nil {
		return appCardFace{}, err
	}
	face := appCardFace{Variant: appActionActionLimits, Subject: subject}
	if p.MaxConcurrent > 0 {
		if current, _, err := a.actionGrants.limitOf(ctx, p.ActionID); err == nil && current != p.MaxConcurrent {
			face.Facts = append(face.Facts, ext.DecisionApprovalFact{Code: "limitChange", Params: map[string]string{
				"from": strconv.Itoa(current), "to": strconv.Itoa(p.MaxConcurrent),
			}})
		}
	}
	return face, nil
}

func appActionDefaultsCard(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
	var p struct {
		ApprovalMode  *string `json:"approvalMode"`
		MaxConcurrent *int    `json:"maxConcurrent"`
	}
	if json.Unmarshal(call.args, &p) != nil {
		return appCardFace{}, errInvalidArguments
	}
	face := appCardFace{Variant: appActionActionLimits}
	if cur, err := a.actionGrants.getDefaults(ctx, call.actor); err == nil {
		if p.ApprovalMode != nil && *p.ApprovalMode != "" && *p.ApprovalMode != cur.ApprovalMode {
			face.Facts = append(face.Facts, ext.DecisionApprovalFact{Code: "defaultMode", Params: map[string]string{
				"from": cur.ApprovalMode, "to": *p.ApprovalMode,
			}})
		}
		if p.MaxConcurrent != nil && *p.MaxConcurrent > 0 && *p.MaxConcurrent != cur.MaxConcurrent {
			face.Facts = append(face.Facts, ext.DecisionApprovalFact{Code: "defaultMax", Params: map[string]string{
				"from": strconv.Itoa(cur.MaxConcurrent), "to": strconv.Itoa(*p.MaxConcurrent),
			}})
		}
	}
	return face, nil
}

func appActionFilePutCard(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
	var p putDocArgs
	if json.Unmarshal(call.args, &p) != nil {
		return appCardFace{}, errInvalidArguments
	}
	subject, err := appCardTaskSubject(ctx, a, call.actor, p.dossierTarget, false)
	if err != nil {
		return appCardFace{}, err
	}
	face := appCardFace{Variant: appActionFilePut, Subject: subject}
	if strings.TrimSpace(p.Path) != "" {
		face.Facts = append(face.Facts, dossierFileListFacts([]string{p.Path})...)
	}
	return face, nil
}

func appActionFileRestoreCard(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
	var in storageArgs
	if jsonx.DecodeStrict(call.args, &in) != nil {
		return appCardFace{}, errInvalidArguments
	}
	cred, err := appBridgeCredential(ctx)
	if err != nil {
		return appCardFace{}, err
	}
	if err := a.appStoragePrecheck(ctx, cred, "kite_restore_storage_items", in); err != nil {
		return appCardFace{}, err
	}
	face := appCardFace{Variant: appActionFileRestore}
	if len(in.Items) > 0 {
		if subject, err := appCardTaskSubject(ctx, a, call.actor, dossierTarget{ActionID: in.Items[0].ActionID}, true); err == nil {
			face.Subject = subject
		}
	}
	paths := []string{}
	for _, item := range in.Items {
		if strings.TrimSpace(item.Path) != "" {
			paths = append(paths, item.Path)
		}
	}
	face.Facts = append(face.Facts, dossierFileListFacts(paths)...)
	return face, nil
}
