package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/mcptools/argcheck"
	"github.com/lumenlanai/kite/wire"
)

type submissionArtifact struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref"`
}

// submissionOption 是交审里的一个可选项。 裁定用 {id,label,detail?}；
// 既有评审请求的 options 是纯字符串数组，两种形态共用同一个 JSON 字段（UnmarshalJSON 兼容）。
type submissionOption struct {
	ID     string `json:"id,omitempty"`
	Label  string `json:"label"`
	Detail string `json:"detail,omitempty"`
}

type submissionOptions []submissionOption

func (o *submissionOptions) UnmarshalJSON(b []byte) error {
	var strs []string
	if json.Unmarshal(b, &strs) == nil {
		out := make(submissionOptions, 0, len(strs))
		for i, s := range strs {
			out = append(out, submissionOption{ID: fmt.Sprint(i + 1), Label: s})
		}
		*o = out
		return nil
	}
	var objs []submissionOption
	if err := json.Unmarshal(b, &objs); err != nil {
		return err
	}
	for i := range objs {
		if objs[i].ID == "" {
			objs[i].ID = fmt.Sprint(i + 1)
		}
	}
	*o = objs
	return nil
}

func (o submissionOptions) MarshalJSON() ([]byte, error) {
	plain := true
	for _, v := range o {
		if v.ID != "" || v.Detail != "" {
			plain = false
			break
		}
	}
	if plain {
		out := make([]string, 0, len(o))
		for _, v := range o {
			out = append(out, v.Label)
		}
		return json.Marshal(out)
	}
	return json.Marshal([]submissionOption(o))
}

func (o submissionOptions) Strings() []string {
	out := make([]string, 0, len(o))
	for _, v := range o {
		if v.Label != "" {
			out = append(out, v.Label)
		}
	}
	return out
}

type submissionPayload struct {
	Port  int    `json:"port,omitempty"`
	Path  string `json:"path,omitempty"`
	Title string `json:"title,omitempty"`
	Note  string `json:"note,omitempty"`
	// ReviewFocus 随调试页交审带到主持，放行后原样落到用户的待决卡。
	ReviewFocus   *wire.ReviewFocus    `json:"reviewFocus,omitempty"`
	Artifacts     []submissionArtifact `json:"artifacts,omitempty"`
	Question      string               `json:"question,omitempty"`
	Context       string               `json:"context,omitempty"`
	Options       submissionOptions    `json:"options,omitempty"`
	RulingOptions submissionOptions    `json:"rulingOptions,omitempty"`
	// 协理递交待裁定：影响哪几路、争点是什么、推荐哪一个选项。
	Lanes     []string `json:"lanes,omitempty"`
	Object    string   `json:"object,omitempty"`
	Recommend string   `json:"recommend,omitempty"`
}
type actionSubmission struct {
	TargetSession string `json:"targetSession,omitempty"`

	LaneKey           string            `json:"laneKey"`
	Kind              string            `json:"kind"`
	Payload           submissionPayload `json:"payload"`
	Audience          string            `json:"audience"`
	RequestedAudience string            `json:"requestedAudience"`
	State             string            `json:"state"`
	Choice            string            `json:"choice,omitempty"` // 裁定选定的 optionId（kind=ruling）
	ReviewMode        string            `json:"reviewMode"`
	SubmittedBy       string            `json:"submittedBy"`
	SourceSession     string            `json:"sourceSession,omitempty"`
	MachineID         string            `json:"machineId,omitempty"`
	Carrier           *LaneCarrier      `json:"carrier,omitempty"`
	HostSession       string            `json:"hostSession,omitempty"`
	HostNote          string            `json:"hostNote,omitempty"`
	Forward           bool              `json:"forward,omitempty"`
	DecisionID        string            `json:"decisionId,omitempty"`
}
type submitReviewArgs struct {
	dossierTarget
	LaneKey        string            `json:"laneKey"`
	Kind           string            `json:"kind"`
	Payload        submissionPayload `json:"payload"`
	Audience       string            `json:"audience,omitempty"`
	MachineID      string            `json:"machineId,omitempty"`
	IdempotencyKey string            `json:"idempotencyKey"`
}
type decideSubmissionArgs struct {
	dossierTarget
	SubmissionID    string `json:"submissionId"`
	ExpectedVersion int    `json:"expectedVersion"`
	Decision        string `json:"decision"`
	Choice          string `json:"choice,omitempty"`
	Note            string `json:"note,omitempty"`
	IdempotencyKey  string `json:"idempotencyKey"`
}

type submitReceipt struct {
	SubmissionID string           `json:"submissionId"`
	Version      int              `json:"version"`
	Status       string           `json:"status"`
	LaneKey      string           `json:"laneKey"`
	Submission   ActionWorkRecord `json:"submission"`
}

type submissionReceiptError struct {
	hintedError
	detail error
}

func (e submissionReceiptError) Unwrap() []error {
	return []error{e.hintedError, e.detail}
}

func (a *App) actionWorkRecord(ctx context.Context, t AgentTask, kind, id string) (ActionWorkRecord, error) {
	row, found, err := a.dossier.GetActionRecord(ctx, t.Owner, t.ID, kind, id)
	if err == nil && !found {
		err = errors.New(kind + "_not_found")
	}
	return row, err
}

func (a *App) submitForReview(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p submitReviewArgs
	if jsonx.DecodeStrictMax(raw, &p, 64<<10) != nil || !ids.ValidIdemKey(p.IdempotencyKey) || !validLaneKey(p.LaneKey) {
		return nil, submissionArguments(p, "invalid_arguments", "laneKey")
	}
	if len(p.Payload.RulingOptions) > 0 {
		if p.Kind != "ruling" || len(p.Payload.Options) > 0 {
			return nil, errInvalidArguments
		}
		p.Payload.Options, p.Payload.RulingOptions = p.Payload.RulingOptions, nil
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, p.dossierTarget)
	if err != nil {
		return nil, err
	}
	actor := a.dossierActorOf(c)
	if err = a.authorizeDossierWrite(t, actor, p.LaneKey); err != nil {
		return nil, err
	}
	lane, found, err := a.dossier.GetLane(ctx, t.Owner, t.ID, p.LaneKey)
	if err != nil {
		return nil, err
	} else if !found {
		return nil, errors.New("lane_not_found")
	}
	g, err := governanceOf(t)
	if err != nil {
		return nil, err
	}
	if err = a.validateSubmissionPayload(p.Kind, p.Payload); err != nil {
		if err.Error() == "submission_payload_required" || errors.Is(err, errInvalidArguments) {
			return nil, submissionArguments(p, err.Error(), "payload")
		}
		return nil, err
	}
	recordID := "sb_" + digest.JSON([]string{actor.writer(), p.IdempotencyKey})[:24]
	payload := p.Payload
	if payload.Path != "" {
		switch p.Kind {
		case "pr", "report", "design", "screenshots":
			artifact, err := a.submissionPathArtifact(ctx, t, p, recordID)
			if err != nil {
				return nil, err
			}
			payload.Artifacts = append(append([]submissionArtifact(nil), payload.Artifacts...), artifact)
		}
	}
	if p.Kind == "ruling" {
		for _, laneKey := range p.Payload.Lanes {
			if !validLaneKey(laneKey) {
				return nil, errors.New("ruling_lane_unknown")
			}
			if _, ok, lerr := a.dossier.GetLane(ctx, t.Owner, t.ID, laneKey); lerr != nil || !ok {
				return nil, errors.New("ruling_lane_unknown")
			}
		}
	}
	if p.Audience == "" {
		p.Audience = "user"
	}
	if p.Audience != "user" && p.Audience != "host" {
		return nil, errInvalidArguments
	}
	sub := actionSubmission{TargetSession: lane.SessionID, LaneKey: p.LaneKey, Kind: p.Kind, Payload: payload, RequestedAudience: p.Audience, Audience: "host", State: "submitted", ReviewMode: g.Policy.ReviewMode, SubmittedBy: actor.writer()}
	if s, ok := a.sessions.Get(callerSessionOf(c)); ok {
		sub.SourceSession, sub.MachineID = s.ID, s.MachineID
		sub.Carrier = &LaneCarrier{Agent: s.Agent, Model: s.Model, Effort: s.Effort, MachineID: s.MachineID, Workspace: s.Workspace, Source: "session"}
		a.stampCarrier(ctx, c.Owner, sub.Carrier)
	} else {
		sub.MachineID = p.MachineID
	}
	if p.MachineID != "" && sub.MachineID != p.MachineID {
		return nil, errMachineDenied
	}
	if sub.MachineID != "" && !a.agentMachineAllowed(c, sub.MachineID) {
		return nil, errMachineDenied
	}
	if sub.Kind == "debug_page" && sub.MachineID == "" {
		return nil, errInvalidArguments
	}
	if sub.ReviewMode == "direct" && sub.RequestedAudience == "user" {
		sub.Audience, sub.Forward = "user", true
	}
	if p.Kind == "ruling" {
		// 协理不能裁定：一律直送主持，即使提交者是协理名下成员。
		sub.Audience, sub.Forward = "host", false
	}
	data, err := json.Marshal(sub)
	if err != nil {
		return nil, err
	}
	row := ActionWorkRecord{Owner: t.Owner, TaskID: t.ID, Kind: "submission", ID: recordID, Data: data}
	row, err = a.dossier.WriteActionRecord(ctx, ActionRecordWrite{Record: row, Idem: actionRecordKey(actor, "submit_for_review", p.IdempotencyKey, p), Guard: TaskGuard{Writable: true, GovernanceJSON: &t.GovernanceJSON}, Now: time.Now()})
	if err != nil {
		return nil, err
	}
	// Retry the durable intent as well as the record. Event and user delivery each
	// have a stable identity; an interrupted response cannot produce a second card.
	if err = json.Unmarshal(row.Data, &sub); err != nil {
		return nil, err
	}
	if sub.Forward {
		row, err = a.deliverSubmission(ctx, t, row)
	} else {
		err = a.notifySubmissionHost(t, row, sub)
	}
	if err != nil {
		return nil, err
	}
	status := "routed_to_host"
	if sub.Forward {
		status = "shown_to_user"
	}
	return submitReceipt{SubmissionID: row.ID, Version: row.Version, Status: status, LaneKey: sub.LaneKey, Submission: row}, nil
}

func (a *App) validateSubmissionPayload(kind string, p submissionPayload) error {
	switch kind {
	case "debug_page", "screenshots", "design", "pr", "report", "ruling":
	default:
		return errInvalidArguments
	}
	if len(p.Path) > 2000 || len(p.Artifacts) > 50 || len(p.Options) > 20 || len(p.Question) > 8000 || len(p.Context) > 16000 || len(p.Title) > 400 || len(p.Note) > 8000 || len(p.Lanes) > 50 || len(p.Object) > 500 || len(p.Recommend) > 20 {
		return errInvalidArguments
	}
	for _, artifact := range p.Artifacts {
		if artifact.Kind == "" || artifact.Ref == "" || len(artifact.Kind) > 64 || len(artifact.Ref) > 2000 {
			return errInvalidArguments
		}
	}
	for _, option := range p.Options {
		if strings.TrimSpace(option.Label) == "" || len(option.Label) > 400 {
			return errInvalidArguments
		}
	}
	if kind == "ruling" {
		if err := validateRulingPayload(p, len(p.Options)); err != nil {
			return err
		}
	} else if kind == "debug_page" {
		if code, ok := portAllowedForTunnel(p.Port, a.cfg.TunnelBlockedPorts); !ok {
			return errors.New(code)
		}
		if _, ok := wire.SafeDebugPath(p.Path); !ok {
			return errInvalidArguments
		}
		if _, _, ok := wire.CleanReviewFocus(p.ReviewFocus); !ok {
			return errInvalidArguments
		}
	} else if len(p.Artifacts) == 0 && strings.TrimSpace(p.Question) == "" && strings.TrimSpace(p.Path) == "" {
		return errors.New("submission_payload_required")
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return scanDossierBytes(raw)
}

var githubSubmissionPR = regexp.MustCompile(`^https://github\.com/([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)/pull/[1-9][0-9]*/?$`)

func isGitHubPRLink(link string) bool {
	parts := githubSubmissionPR.FindStringSubmatch(link)
	return parts != nil && !slices.Contains(parts[1:], ".") && !slices.Contains(parts[1:], "..")
}

func submissionArguments(p submitReviewArgs, code, field string) *argcheck.ArgError {
	example := argcheck.SubmissionExample(p.Kind, p.LaneKey)
	if p.ActionID != "" {
		example["actionId"] = p.ActionID
	} else if p.Codename != "" {
		delete(example, "actionId")
		example["codename"] = p.Codename
	}
	if ids.ValidIdemKey(p.IdempotencyKey) {
		example["idempotencyKey"] = p.IdempotencyKey
	}
	if p.MachineID != "" && scanDossierText(p.MachineID) == nil {
		example["machineId"] = p.MachineID
	}
	return &argcheck.ArgError{Code: code, Tool: sessiontools.SubmitForReview,
		Problems: []argcheck.Problem{{Path: field, Issue: "invalid"}}, Example: example,
		Guidance: agenttext.T(agenttext.ZH, "submission.payload.fix", nil)}
}

func (a *App) submissionPathArtifact(ctx context.Context, t AgentTask, p submitReviewArgs, recordID string) (submissionArtifact, error) {
	path := strings.TrimSpace(p.Payload.Path)
	if len(p.Payload.Artifacts) >= 50 {
		return submissionArtifact{}, submissionArguments(p, "invalid_arguments", "payload.artifacts")
	}
	if p.Kind == "pr" {
		if !isGitHubPRLink(path) {
			return submissionArtifact{}, submissionArguments(p, "invalid_arguments", "payload.path")
		}
		return submissionArtifact{Kind: "pr", Ref: path}, nil
	}
	if !validDocPath(path) {
		return submissionArtifact{}, submissionArguments(p, "invalid_arguments", "payload.path")
	}
	// A replay keeps the immutable version stored by the first call. The
	// idempotency claim still checks the original arguments before returning it.
	row, found, err := a.dossier.GetActionRecord(ctx, t.Owner, t.ID, "submission", recordID)
	if err != nil {
		return submissionArtifact{}, err
	}
	if found {
		var prior actionSubmission
		if err := json.Unmarshal(row.Data, &prior); err != nil {
			return submissionArtifact{}, err
		}
		if prior.Kind == p.Kind && prior.Payload.Path == p.Payload.Path && len(prior.Payload.Artifacts) > len(p.Payload.Artifacts) {
			return prior.Payload.Artifacts[len(prior.Payload.Artifacts)-1], nil
		}
	}
	doc, found, err := a.actionDocAt(ctx, t.Owner, t.ID, path, 0)
	if err != nil {
		return submissionArtifact{}, err
	}
	if !found {
		return submissionArtifact{}, submissionArguments(p, "doc_not_found", "payload.path")
	}
	return submissionArtifact{Kind: "doc", Ref: viewActionFile(doc).Link}, nil
}

func (a *App) notifySubmissionHost(t AgentTask, row ActionWorkRecord, sub actionSubmission) error {
	if sub.SourceSession == "" {
		return a.notifyCredentialSubmission(t, row, sub)
	}
	sess, ok := a.sessions.Get(sub.SourceSession)
	if !ok {
		return errors.New("session_not_found")
	}
	// The event belongs to the action. memberRecipient resolves its current host
	// again at delivery time, so a replacement host can receive the same fact.
	return a.storeLoopEvent(t.Owner, sessiontools.EventSubmissionRequested, &sess, "", "", map[string]any{"submissionId": row.ID, "submissionVersion": row.Version, "laneKey": sub.LaneKey, "kind": sub.Kind, "summary": "成员 " + sub.LaneKey + " 已交审，等主持处理。"}, "submission:"+t.ID+":"+row.ID)
}

func (a *App) decideSubmission(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p decideSubmissionArgs
	if jsonx.DecodeStrictMax(raw, &p, 64<<10) != nil || !ids.ValidIdemKey(p.IdempotencyKey) || p.SubmissionID == "" || len(p.SubmissionID) > 64 || p.ExpectedVersion < 1 || len(p.Note) > 8000 || (p.Decision != "pass" && p.Decision != "must_fix") {
		return nil, errInvalidArguments
	}
	if p.Decision == "must_fix" && strings.TrimSpace(p.Note) == "" {
		return nil, errors.New("submission_return_reason_required")
	}
	if err := scanDossierText(p.Note); err != nil {
		return nil, err
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, p.dossierTarget)
	if err != nil {
		return nil, err
	}
	actor := a.dossierActorOf(c)
	if err = a.authorizeDossierWrite(t, actor, ""); err != nil {
		return nil, err
	}
	row, err := a.actionWorkRecord(ctx, t, "submission", p.SubmissionID)
	if err != nil {
		if err.Error() == "submission_not_found" {
			var pending actionDigestState
			if err := a.projectSubmissions(ctx, t, "", &pending); err != nil {
				return nil, err
			}
			return nil, submissionReceiptError{
				hintedError: hintedError{code: "submission_not_found", hint: agenttext.T(agenttext.ZH, "submission.not_found", agenttext.P{"got": p.SubmissionID})},
				detail:      storageErr("submission_not_found", map[string]any{"pending": pending.PendingSubmissions}),
			}
		}
		return nil, err
	}
	var sub actionSubmission
	if err = json.Unmarshal(row.Data, &sub); err != nil {
		return nil, err
	}
	// 普通交审的原票重放也已完成：不能再次进入 queueSessionDelivery 下发同一附言。
	if (row.Version == p.ExpectedVersion || sub.Kind != "ruling" && row.Version == p.ExpectedVersion+1) && sub.State == "host_passed" && p.Decision == "pass" {
		if sub.Kind == "ruling" && sub.Choice != p.Choice {
			return nil, errors.New("submission_already_decided")
		}
		return row, nil // Passing review never creates a user delivery, including retries.
	}
	if row.Version == p.ExpectedVersion && sub.State != "submitted" {
		return nil, errors.New("submission_state_invalid")
	}
	if sub.Kind == "ruling" && p.Decision == "pass" {
		options := make([]map[string]string, 0, len(sub.Payload.Options))
		for _, option := range sub.Payload.Options {
			options = append(options, map[string]string{"id": option.ID, "label": option.Label})
		}
		if p.Choice == "" {
			return nil, storageErr("ruling_choice_required", map[string]any{"options": options})
		}
		if findSubmissionOption(sub.Payload.Options, p.Choice) == nil {
			return nil, storageErr("ruling_choice_invalid", map[string]any{"options": options})
		}
		sub.Choice = p.Choice
	}
	sub.State, sub.HostNote, sub.HostSession = "host_passed", p.Note, callerSessionOf(c)
	sub.Forward, sub.Audience = false, "host"
	if p.Decision == "must_fix" {
		sub.State = "host_returned"
	}
	row.Data, err = json.Marshal(sub)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	review := &LaneReview{SubmissionID: row.ID, Verdict: p.Decision, SessionID: sub.HostSession, At: now}
	if sub.Kind == "ruling" && p.Decision == "pass" {
		review.Verdict, review.Choice = "ruled", p.Choice
	}
	if sess, ok := a.sessions.Get(sub.HostSession); ok {
		review.Agent = sess.Agent
	}
	guard := TaskGuard{Writable: true, GovernanceJSON: &t.GovernanceJSON}
	if actor.Kind == dossierActorSession {
		guard.Host = actor.ID
	}
	var returnDelivery *sessionDelivery
	returnWhenBusy := "queue"
	returnTarget := submissionReturnTarget(sub)
	if sub.Kind == "ruling" {
		returnTarget = sub.SourceSession
		if returnTarget == "" {
			returnTarget = sub.TargetSession
		}
	}
	if targetSession, ok := a.sessions.Get(returnTarget); ok {
		returnWhenBusy = a.defaultWhenBusy(ctx, sub.HostSession, targetSession)
	}
	if sub.Kind == "ruling" && p.Decision == "pass" {
		target := sub.SourceSession
		if target == "" {
			target = sub.TargetSession
		}
		if sess, ok := a.sessions.Get(target); ok && sess.Running {
			recipient, found, lookupErr := lookupMachineOwner(a.authn, sess.MachineID)
			if lookupErr == nil && found && recipient != "" {
				id := fmt.Sprintf("submission-return:%s:%d", row.ID, p.ExpectedVersion+1)
				body := rulingReturnBody(row.ID, sub, p.Note)
				returnDelivery = &sessionDelivery{Owner: t.Owner, Recipient: recipient, SessionID: target, DeliveryID: id, Text: body, TextHash: deliveryHash(body), TextLength: len(body), Source: "mcp", State: "pending", WhenBusy: returnWhenBusy, Origin: &wire.DeliveryOrigin{Kind: wire.OriginSession, SessionID: sub.HostSession}, CreatedAt: now, UpdatedAt: now}
			}
		}
	} else if p.Decision == "must_fix" || p.Decision == "pass" && strings.TrimSpace(p.Note) != "" {
		target := submissionReturnTarget(sub)
		if sess, ok := a.sessions.Get(target); ok && sess.Running {
			if _, code := a.deliverySession(t.Owner, target, true); code != "" {
				return nil, errors.New(code)
			}
			recipient, found, lookupErr := lookupMachineOwner(a.authn, sess.MachineID)
			if lookupErr != nil || !found || recipient == "" {
				return nil, errDeliveryUnavailable
			}
			id := fmt.Sprintf("submission-return:%s:%d", row.ID, p.ExpectedVersion+1)
			body := a.submissionNoteBody(sub)
			if !sessionMessageValid(body) {
				return nil, errInvalidArguments
			}
			returnDelivery = &sessionDelivery{Owner: t.Owner, Recipient: recipient, SessionID: target, DeliveryID: id, Text: body, TextHash: deliveryHash(body), TextLength: len(body), Source: "mcp", State: "pending", WhenBusy: returnWhenBusy, Origin: &wire.DeliveryOrigin{Kind: wire.OriginSession, SessionID: sub.HostSession}, CreatedAt: now, UpdatedAt: now}
		}
	}
	row, err = a.dossier.WriteActionRecord(ctx, ActionRecordWrite{Record: row, ExpectedVersion: p.ExpectedVersion, Idem: actionRecordKey(actor, "decide_submission", p.IdempotencyKey, p), Guard: guard, ReviewFact: &LaneFact{Owner: t.Owner, TaskID: t.ID, LaneKey: sub.LaneKey, TargetSession: &sub.TargetSession, Review: review, At: now}, ReturnDelivery: returnDelivery, DeliveryStore: a.deliveries, Now: now})
	if err != nil {
		if errors.Is(err, errDossierConflict) {
			if current, readErr := a.actionWorkRecord(ctx, t, "submission", p.SubmissionID); readErr == nil && current.Version != p.ExpectedVersion {
				return nil, submissionReceiptError{
					hintedError: hintedError{code: errDossierConflict.Error()},
					detail:      errors.Join(err, storageErr(errDossierConflict.Error(), map[string]any{"currentVersion": current.Version})),
				}
			}
		}
		return nil, err
	}
	if sub.Kind == "ruling" && p.Decision == "pass" {
		if err := json.Unmarshal(row.Data, &sub); err != nil {
			return nil, err
		}
		result := map[string]any{"submission": row, "memberNotified": false}
		target := sub.SourceSession
		if target == "" {
			target = sub.TargetSession
		}
		if sess, ok := a.sessions.Get(target); ok && sess.Running {
			id := fmt.Sprintf("submission-return:%s:%d", row.ID, row.Version)
			d, derr := a.queueSessionDelivery(ctx, t.Owner, target, id, rulingReturnBody(row.ID, sub, sub.HostNote), "mcp", nil, deliveryOpts{WhenBusy: returnWhenBusy, Origin: &wire.DeliveryOrigin{Kind: wire.OriginSession, SessionID: sub.HostSession}})
			if derr != nil {
				result["reason"], result["deliveryId"] = derr.Error(), id
			} else {
				if a.hub.DaemonOnline(sess.MachineID) {
					d = a.awaitDeliveryReceipt(ctx, d)
				}
				result["receipt"] = receiptOf(d)
				result["memberNotified"], result["deliveryId"] = true, d.DeliveryID
				if d.State == "failed" || d.Outcome == wire.DeliverFailed {
					result["memberNotified"], result["reason"] = false, d.Reason
				}
			}
		} else {
			result["reason"] = "session_unavailable"
		}
		if notified, _ := result["memberNotified"].(bool); !notified {
			reason, _ := result["reason"].(string)
			if err := a.noticeRulingReturnFailed(ctx, t, row, target, reason); err != nil {
				return nil, err
			}
		}
		var evSess *Session
		if sess, ok := a.sessions.Get(target); ok {
			evSess = &sess
		}
		_ = a.storeLoopEvent(t.Owner, sessiontools.EventSubmissionDecided, evSess, "", "", map[string]any{
			"submissionId": row.ID, "kind": "ruling", "choice": p.Choice, "note": p.Note,
			"sessionId": sub.TargetSession, "taskId": t.ID, "laneKey": sub.LaneKey,
		}, "submission-decided:"+row.ID)
		return result, nil
	}
	if p.Decision == "must_fix" || p.Decision == "pass" && strings.TrimSpace(p.Note) != "" {
		if err := json.Unmarshal(row.Data, &sub); err != nil {
			return nil, err
		}
		result := map[string]any{"submission": row, "memberNotified": false}
		target := submissionReturnTarget(sub)
		sess, ok := a.sessions.Get(target)
		if !ok {
			result["reason"] = "submission_source_session_not_found"
			return result, nil
		}
		if !sess.Running {
			result["reason"] = "submission_source_session_ended"
			return result, nil
		}
		id := fmt.Sprintf("submission-return:%s:%d", row.ID, row.Version)
		body := a.submissionNoteBody(sub)
		d, err := a.queueSessionDelivery(ctx, t.Owner, target, id, body, "mcp", nil, deliveryOpts{WhenBusy: returnWhenBusy, Origin: &wire.DeliveryOrigin{Kind: wire.OriginSession, SessionID: sub.HostSession}})
		if err != nil {
			result["reason"] = err.Error()
			result["deliveryId"] = id
			return result, nil
		}
		if a.hub.DaemonOnline(sess.MachineID) {
			d = a.awaitDeliveryReceipt(ctx, d)
		}
		result["receipt"] = receiptOf(d)
		if d.State == "failed" || d.Outcome == wire.DeliverFailed {
			result["reason"], result["deliveryId"] = d.Reason, d.DeliveryID
			return result, nil
		}
		result["memberNotified"], result["deliveryId"] = true, d.DeliveryID
		return result, nil
	}
	return row, nil
}

// submissionNoteBody 共用退回与通过附言的送达内容，调度与幂等沿用同一条路径。
func (a *App) submissionNoteBody(sub actionSubmission) string {
	if sub.State == "host_passed" {
		return agenttext.T(a.agentLocaleOf(submissionReturnTarget(sub)), "submission.return.pass", agenttext.P{"note": sub.HostNote})
	}
	// 退回沿用原来的中文正文；本次只新增通过附言，不改变已有 ruling / must_fix 的内容。
	return agenttext.T(agenttext.ZH, "submission.return.must_fix", agenttext.P{"note": sub.HostNote})
}

func (a *App) projectSubmissions(ctx context.Context, t AgentTask, lane string, p *actionDigestState) error {
	rows, err := a.dossier.ListActionRecords(ctx, t.Owner, t.ID, "submission")
	if err != nil {
		return err
	}
	p.Submissions = []ActionWorkRecord{}
	p.PendingSubmissions = []pendingSubmission{}
	for _, r := range rows {
		var sub actionSubmission
		if err = json.Unmarshal(r.Data, &sub); err != nil {
			return err
		}
		if lane != "" && sub.LaneKey != lane {
			continue
		}
		p.Submissions = append(p.Submissions, r)
		if sub.State == "submitted" || (sub.State == "host_passed" && sub.Forward) {
			p.PendingSubmissions = append(p.PendingSubmissions, pendingSubmission{
				SubmissionID: r.ID, Version: r.Version, LaneKey: sub.LaneKey, Kind: sub.Kind, State: sub.State, SubmittedAt: r.CreatedAt,
			})
		}
		if sub.State != "submitted" || sub.Kind == "ruling" {
			continue
		}
		for i := range p.Lanes {
			v := &p.Lanes[i]
			if v.LaneKey == sub.LaneKey && v.Status != laneStatusDropped {
				// 待审推出 in_review 是正常推导，不是冲突（EF §E3）；冲突只由 laneConflictOf 判。
				v.Status, v.Derived.Status, v.Derived.Reason = laneStatusInReview, laneStatusInReview, "submission_pending"
			}
		}
	}
	sort.SliceStable(p.PendingSubmissions, func(i, j int) bool {
		return p.PendingSubmissions[i].SubmittedAt.After(p.PendingSubmissions[j].SubmittedAt)
	})
	if len(p.PendingSubmissions) > 20 {
		p.PendingSubmissions = p.PendingSubmissions[:20]
	}
	return nil
}

// ── 裁定─────────────────────────────────────────────────────

var rulingOptionIDRe = regexp.MustCompile(`^(?:[a-z][a-z0-9_]{0,15}|[1-9][0-9]?)$`)

func validateRulingPayload(p submissionPayload, n int) error {
	if n < 2 || n > 4 || strings.TrimSpace(p.Question) == "" || len(strings.TrimSpace(p.Question)) > 8000 {
		return errors.New("ruling_options_invalid")
	}
	seen := map[string]bool{}
	for _, opt := range p.Options {
		if !rulingOptionIDRe.MatchString(opt.ID) || seen[opt.ID] || strings.TrimSpace(opt.Label) == "" || len(opt.Label) > 200 || len(opt.Detail) > 2000 {
			return errors.New("ruling_options_invalid")
		}
		seen[opt.ID] = true
	}
	if p.Recommend != "" && !seen[p.Recommend] {
		return errors.New("ruling_options_invalid")
	}
	if len(p.Lanes) == 0 || len(p.Lanes) > 50 || strings.TrimSpace(p.Object) == "" {
		return errInvalidArguments
	}
	return nil
}

func findSubmissionOption(options submissionOptions, id string) *submissionOption {
	for i := range options {
		if options[i].ID == id {
			return &options[i]
		}
	}
	for i := range options {
		if options[i].Label == id {
			return &options[i]
		}
	}
	return nil
}

// rulingReturnBody 是回送给提交者的正文（给智能体读，不是产品文案）。
func rulingReturnBody(submissionID string, sub actionSubmission, note string) string {
	label := sub.Choice
	if opt := findSubmissionOption(sub.Payload.Options, sub.Choice); opt != nil {
		label = opt.Label
	}
	var b strings.Builder
	fmt.Fprintf(&b, "主持裁定（%s）：%s\n", submissionID, sub.Payload.Question)
	fmt.Fprintf(&b, "选定：%s（%s）\n", label, sub.Choice)
	if strings.TrimSpace(note) != "" {
		b.WriteString(strings.TrimSpace(note))
		b.WriteString("\n")
	}
	return b.String()
}

func submissionOptionsFromStrings(in []string) submissionOptions {
	out := make(submissionOptions, 0, len(in))
	for _, s := range in {
		out = append(out, submissionOption{Label: s})
	}
	return out
}

func (a *App) noticeRulingReturnFailed(ctx context.Context, t AgentTask, row ActionWorkRecord, target, reason string) error {
	detail := map[string]any{"v": sessiontools.EventVersion, "taskId": t.ID, "sessionId": target, "noticeKind": "ruling_return_failed", "submissionId": row.ID, "code": reason, "title": "裁定回送"}
	class, severity := sessiontools.ClassifyEvent(sessiontools.EventSessionNotice, detail)
	detail["class"], detail["severity"] = class, severity
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	ev, _, err := a.agentEvents.AppendAgentEvent(ctx, AgentEvent{Owner: t.Owner, Kind: sessiontools.EventSessionNotice, SessionID: target, Payload: raw}, fmt.Sprintf("ruling-return-failed:%s:%d", row.ID, row.Version))
	if err != nil {
		return err
	}
	recipient := a.laneEventRecipient(t, ActionLane{})
	if recipient == "" {
		return nil
	}
	return a.upsertMemberNotice(ctx, memberNoticeRow{Owner: t.Owner, Recipient: recipient, Member: target, Event: ev})
}

// TargetSession is the reviewed lane. SourceSession is the conversation which
// actually submitted (for example a reviewer); return feedback to that source.
func submissionReturnTarget(sub actionSubmission) string {
	if sub.SourceSession != "" {
		return sub.SourceSession
	}
	return sub.TargetSession
}
