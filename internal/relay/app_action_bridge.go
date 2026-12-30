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

func (a *App) appActionManageError(tool string, err error) error {
	if err == nil || errors.Is(err, errAppMustAsk) {
		return err
	}
	if (tool == sessiontools.EndAction || tool == sessiontools.SetActionConcurrency) && err.Error() == "task_not_found" {
		err = errActionNotFound
	}
	return a.dossierMCPError(err)
}

func appActionManageRun(a *App, ctx context.Context, call appWriteCall) (any, error) {
	cred, err := appBridgeCredential(ctx)
	if err != nil {
		return nil, err
	}
	if a.tasks == nil || a.dossier == nil {
		return nil, errors.New("request_unavailable")
	}
	var out any
	switch call.tool {
	case sessiontools.EndAction:
		out, err = a.agentEndActionTool(ctx, cred, call.args)
	case sessiontools.SetActionConcurrency:
		out, err = a.agentSetActionConcurrency(ctx, cred, call.args)
	case sessiontools.SetActionDefaults:
		out, err = a.agentSetActionDefaults(ctx, cred, call.args)
	default:
		out, err = a.agentDossierDispatch(ctx, cred, call.tool, call.args)
	}
	if err != nil {
		return nil, a.appActionManageError(call.tool, err)
	}
	return out, nil
}

func appActionFilesRun(a *App, ctx context.Context, call appWriteCall) (any, error) {
	cred, err := appBridgeCredential(ctx)
	if err != nil {
		return nil, err
	}
	if a.tasks == nil || a.dossier == nil {
		return nil, errors.New("request_unavailable")
	}
	var out any
	switch call.tool {
	case "kite_restore_storage_items", "kite_preview_storage_cleanup":
		out, err = a.agentStorageTool(ctx, cred, call.tool, call.args)
	default:
		out, err = a.agentDossierDispatch(ctx, cred, call.tool, call.args)
	}
	if err != nil {
		if errors.Is(err, errAppMustAsk) {
			return nil, err
		}
		return nil, a.dossierMCPError(err)
	}
	return out, nil
}

func appCardTask(ctx context.Context, a *App, actor string, target dossierTarget, plain bool) (AgentTask, error) {
	if plain {
		return a.resolveRenameTask(ctx, actor, target)
	}
	return a.resolveDossierTask(ctx, actor, target)
}

func appCardSubjectOf(task AgentTask) string {
	if strings.TrimSpace(task.Title) != "" {
		return task.Title
	}
	return task.Codename
}

func appCardTaskSubject(ctx context.Context, a *App, actor string, target dossierTarget, plain bool) (string, error) {
	task, err := appCardTask(ctx, a, actor, target, plain)
	if err != nil {
		return "", err
	}
	return appCardSubjectOf(task), nil
}

func appCardFirstLine(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}

func appCardFact(code, key, value string) ext.DecisionApprovalFact {
	return ext.DecisionApprovalFact{Code: code, Params: map[string]string{key: value}}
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
	name := strings.TrimSpace(p.Codename)
	face := appCardFace{Variant: appActionActionDraft, Subject: name}
	if name != "" {
		face.Facts = append(face.Facts, appCardFact("actionName", "name", name))
	}
	if line := appCardFirstLine(p.Goal); line != "" {
		face.Facts = append(face.Facts, appCardFact("goal", "text", line))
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
	face := appCardFace{Variant: appActionActionRename, Subject: subject}
	if name := strings.TrimSpace(p.Name); name != "" {
		face.Facts = append(face.Facts, appCardFact("newName", "name", name))
	}
	return face, nil
}

func appActionTodoCard(a *App, ctx context.Context, call appWriteCall, variant string) (appCardFace, error) {
	var p struct {
		dossierTarget
		TodoID int64  `json:"todoId"`
		State  string `json:"state"`
		Text   string `json:"text"`
	}
	if json.Unmarshal(call.args, &p) != nil {
		return appCardFace{}, errInvalidArguments
	}
	task, err := appCardTask(ctx, a, call.actor, p.dossierTarget, false)
	if err != nil {
		return appCardFace{}, err
	}
	todos, err := a.dossier.ListTodos(ctx, call.actor, task.ID, false)
	if err != nil {
		return appCardFace{}, errors.New("request_unavailable")
	}
	var todo ActionTodo
	found := false
	for _, td := range todos {
		if td.ID == p.TodoID {
			todo, found = td, true
			break
		}
	}
	if !found {
		return appCardFace{}, errTodoNotFound
	}
	face := appCardFace{Variant: variant, Subject: appCardSubjectOf(task)}
	if body := strings.TrimSpace(todo.Body); body != "" {
		face.Facts = append(face.Facts, appCardFact("todoItem", "text", body))
	}
	if variant == appActionTodoState {
		if state := strings.TrimSpace(p.State); state != "" && state != todo.State {
			face.Facts = append(face.Facts, ext.DecisionApprovalFact{Code: "settingChange", Params: map[string]string{
				"field": "state", "from": todo.State, "to": state,
			}})
		}
	} else if reply := appCardFirstLine(p.Text); reply != "" {
		face.Facts = append(face.Facts, appCardFact("todoReply", "text", reply))
	}
	return face, nil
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
		DependsOn    *dependencyInput `json:"dependsOn"`
		DependencyID string           `json:"dependencyId"`
	}
	if json.Unmarshal(call.args, &p) != nil {
		return appCardFace{}, errInvalidArguments
	}
	task, err := appCardTask(ctx, a, call.actor, p.dossierTarget, false)
	if err != nil {
		return appCardFace{}, err
	}
	variant := appActionDependencyAdd
	if call.tool == sessiontools.RemoveActionDependency {
		variant = appActionDependencyRemove
	}
	face := appCardFace{Variant: variant, Subject: appCardSubjectOf(task)}
	name := ""
	if variant == appActionDependencyAdd {
		if p.DependsOn == nil {
			return appCardFace{}, errInvalidArguments
		}
		if p.DependsOn.Kind == depKindAction {
			dep, err := a.resolveDependency(ctx, task, *p.DependsOn)
			if err != nil {
				return appCardFace{}, err
			}
			name = dep.Label
		}
	} else {
		deps, err := a.dossier.ListDependencies(ctx, call.actor, task.ID)
		if err != nil {
			return appCardFace{}, errors.New("request_unavailable")
		}
		found := false
		for _, dep := range deps {
			if dep.ID == p.DependencyID {
				name, found = dep.Label, true
				break
			}
		}
		if !found {
			return appCardFace{}, errDependencyNotFound
		}
	}
	if strings.TrimSpace(name) != "" {
		face.Facts = append(face.Facts, appCardFact("actionName", "name", name))
	}
	return face, nil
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
	face := appCardFace{Variant: appActionActionUpdate, Subject: subject}
	seen := map[string]bool{}
	items := []string{}
	for _, op := range p.Ops {
		name := strings.TrimSpace(op.Op)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		items = append(items, name)
	}
	if len(items) > 0 {
		face.Facts = append(face.Facts, appCardFact("actionChanges", "items", strings.Join(items, ", ")))
	}
	return face, nil
}

func appActionLimitsCard(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
	var p struct {
		ActionID      string `json:"actionId"`
		MaxConcurrent int    `json:"maxConcurrent"`
	}
	if json.Unmarshal(call.args, &p) != nil {
		return appCardFace{}, errInvalidArguments
	}
	subject, err := appCardTaskSubject(ctx, a, call.actor, dossierTarget{ActionID: p.ActionID}, true)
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
