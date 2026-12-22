package relay

import (
	"context"
	"encoding/json"
	"errors"
	"path"
	"sort"
	"strings"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/mcptools/argcheck"
)

type docPathMachine struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

type docPathAttribution struct {
	machineID string
	missing   func() error
}

func (a *App) docMachine(ctx context.Context, c agentCredential, doc ActionDoc) *docPathMachine {
	if doc.WriterKind != dossierActorSession {
		return nil
	}
	id := ""
	if session, ok := a.sessions.Get(doc.WriterID); ok {
		id = session.MachineID
	} else if session, ok := a.visibleArchivedSession(ctx, c.Owner, doc.WriterID); ok {
		id = session.MachineID
	}
	if id == "" || c.MachineMode == machineModeExhausted || !a.agentMachineAllowed(c, id) {
		return nil
	}
	name := a.ownedMachineName(c.Owner, id)
	if name == "" {
		name = id
	}
	return &docPathMachine{ID: id, Name: name}
}

func (a *App) agentReadActionDoc(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var args struct {
		dossierTarget
		Path    string `json:"path"`
		Version int    `json:"version"`
		Offset  int    `json:"offset"`
		Limit   int    `json:"limit"`
	}
	if jsonx.DecodeStrict(raw, &args) != nil || args.Version < 0 || args.Offset < 0 || args.Limit < 0 {
		return nil, errInvalidArguments
	}
	task, err := a.resolveDossierTask(ctx, c.Owner, args.dossierTarget)
	if err != nil {
		return nil, err
	}
	doc, err := a.readActionDoc(ctx, c.Owner, task.ID, args.Path, args.Version, args.Offset, args.Limit)
	if errors.Is(err, errDocNotFound) {
		return nil, a.actionDocSuggestions(ctx, task, args.Path)
	}
	if err != nil {
		return nil, err
	}
	return struct {
		docSlice
		PathMachine *docPathMachine `json:"pathMachine,omitempty"`
	}{doc, a.docMachine(ctx, c, doc.ActionDoc)}, nil
}

func (a *App) putDocAttribution(c agentCredential, actionID string, q putDocArgs) (docPathAttribution, error) {
	machine := ""
	if session, ok := a.sessions.Get(callerSessionOf(c)); ok && a.agentMachineAllowed(c, session.MachineID) {
		machine = session.MachineID
	}
	if q.MachineID != "" {
		if c.MachineMode == machineModeExhausted || !a.agentMachineAllowed(c, q.MachineID) {
			return docPathAttribution{}, errMachineDenied
		}
		if q.MachineID != machine {
			return docPathAttribution{}, hintedError{code: "doc_path_machine_override_unavailable",
				hint: agenttext.T(a.agentLocaleOf(callerSessionOf(c)), "dossier.local_path.override_unavailable", nil)}
		}
	}
	if machine != "" {
		return docPathAttribution{machineID: machine}, nil
	}
	return docPathAttribution{missing: func() error {
		exampleID := ""
		for _, item := range a.Web().ListMachines() {
			if c.MachineMode != machineModeExhausted && a.agentMachineAllowed(c, item.ID) && (exampleID == "" || item.ID < exampleID) {
				exampleID = item.ID
			}
		}
		if exampleID == "" {
			exampleID = "<machineId>"
		}
		args := map[string]any{"actionId": actionID, "path": q.Path, "content": "See ~/worktree/project/README.md", "machineId": exampleID}
		if q.Content != nil && len(*q.Content) <= 4096 && scanDossierText(*q.Content) == nil {
			args["content"] = *q.Content
		}
		if q.Kind != "" {
			args["kind"] = q.Kind
		}
		if q.ExpectedVersion != nil {
			args["expectedVersion"] = q.ExpectedVersion
		}
		if q.ExpectedRevision != nil {
			args["expectedRevision"] = q.ExpectedRevision
		}
		return &argcheck.ArgError{Code: "local_path_reference", Tool: sessiontools.PutActionDoc, Example: args,
			Guidance: agenttext.T(a.agentLocaleOf(callerSessionOf(c)), "dossier.local_path.machine_required", nil)}
	}}, nil
}

type actionDocMissing struct {
	Path        string   `json:"path"`
	Suggestions []string `json:"suggestions"`
	NextTool    string   `json:"nextTool"`
}

func (e actionDocMissing) Error() string { return errDocNotFound.Error() }
func (e actionDocMissing) Unwrap() error { return errDocNotFound }

func (a *App) actionDocSuggestions(ctx context.Context, t AgentTask, requested string) actionDocMissing {
	out := actionDocMissing{Path: requested, Suggestions: []string{}, NextTool: sessiontools.ListActionFiles}
	if !validDocPath(requested) {
		return out
	}
	// The same owner/task reader as kite_list_action_files supplies active files.
	var sameDir []string
	base, dir := path.Base(requested), path.Dir(requested)
	for after := ""; ; {
		page, err := a.listActionFiles(ctx, t.Owner, t.ID, after, 100)
		if err != nil {
			break
		}
		for _, file := range page.Files {
			if strings.EqualFold(path.Base(file.Path), base) {
				if len(out.Suggestions) < 5 {
					out.Suggestions = append(out.Suggestions, file.Path)
				}
			} else if path.Dir(file.Path) == dir && len(sameDir) < 5 {
				sameDir = append(sameDir, file.Path)
			}
		}
		if !page.Truncated || len(out.Suggestions) == 5 {
			break
		}
		after = page.NextAfter
		if after == "" {
			break
		}
	}
	sort.Strings(sameDir)
	out.Suggestions = append(out.Suggestions, sameDir[:min(len(sameDir), 5-len(out.Suggestions))]...)
	return out
}

type dossierRevisionAhead struct {
	Revision uint64             `json:"dossierRevision"`
	Example  *updateDossierArgs `json:"example,omitempty"`
}

func (e dossierRevisionAhead) Error() string { return errInvalidArguments.Error() }
func (e dossierRevisionAhead) Unwrap() error { return errInvalidArguments }

func dossierUpdateExample(err error, args updateDossierArgs) error {
	var ahead dossierRevisionAhead
	if errors.As(err, &ahead) {
		args.ExpectedRevision = &ahead.Revision
		body, marshalErr := json.Marshal(args)
		if marshalErr == nil && scanDossierBytes(body) == nil {
			ahead.Example = &args
		}
		return ahead
	}
	return err
}
