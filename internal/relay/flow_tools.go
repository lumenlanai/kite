package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/flows"
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

// What a tool step may do once a run is confirmed. Everything is judged again
// as an unattended agent against what the confirmation froze, before the call
// is recorded and again before it is sent. Nothing here changes anything: the
// engine records, asks and sends.

const flowSettleTries = 5

// Resource kinds with rules of their own when a step deletes.
const (
	flowKindServer        = "server"
	flowKindDisk          = "disk"
	flowKindIP            = "ip"
	flowKindSnapshot      = "snapshot"
	flowKindSecurityGroup = "security_group"
)

type flowPlugins struct{ a *App }

// flowTool is the installed tool a step would call now.
type flowTool struct {
	at      pluginAt
	service mcpService
	tool    mcpCatalogTool
	digest  string // version:manifest digest
}

func flowFrozenOf(list []flowFrozenStep, stepID string) (flowFrozenStep, bool) {
	i := slices.IndexFunc(list, func(f flowFrozenStep) bool { return f.StepID == stepID })
	if i < 0 {
		return flowFrozenStep{}, false
	}
	return list[i], true
}

// target finds the tool and what stands in the way of calling it. A plugin that
// changed since the confirmation is not in the way here: the caller compares
// the digest.
func (f flowPlugins) target(ctx context.Context, owner string, ref wire.FlowTool, frozen flowFrozenStep) (flowTool, string, error) {
	var out flowTool
	const blocked = wire.FlowReasonDependencyBlocked
	ctx = withPluginIndex(ctx)
	index, err := f.a.pluginIndexFor(ctx, owner)
	if err != nil {
		return out, "", err
	}
	at, installed := index.choose(ref.Plugin, 0)
	if !installed || !trustedPlugin(at.install.Source) {
		return out, blocked, nil
	}
	out.at, out.digest = at, at.install.Version+":"+at.install.ManifestSHA256
	out.service, out.tool, err = f.a.authorizeOpsTool(ctx, owner, at.service.ID, ref.Name, false)
	var refused mcpError
	var problem addonProblem
	if errors.As(err, &refused) || errors.As(err, &problem) {
		return out, blocked, nil
	}
	if err != nil {
		return out, "", err
	}
	if opsGate(out.service, out.tool, "flow", false, true) == opsDeny {
		return out, wire.FlowReasonPolicyDenied, nil
	}
	epoch := ""
	if out.service.AuthKind != "none" {
		binding, err := f.a.mcpReadBinding(ctx, out.service.ID, owner)
		if err != nil {
			return out, "", err
		}
		epoch = opsDigest([]byte(binding.ItemID), []byte(binding.CredentialRef), []byte(binding.MethodID))
	}
	if out.service.ID != frozen.ServiceID || epoch != frozen.BindingEpoch {
		return out, blocked, nil
	}
	return out, "", nil
}

// flowStepArgs fills a frozen step's arguments. Without a release time its
// marker stays, which is the form a call's argument digest is taken of. A value
// an earlier step did not return is an error.
func flowStepArgs(frozen flowFrozenStep, inputs map[string]string, steps []flowRunStep, releaseAt string) (json.RawMessage, error) {
	var value any = map[string]any{}
	if len(frozen.Args) > 0 {
		var err error
		if value, err = flowDecode(frozen.Args); err != nil {
			return nil, err
		}
	}
	if _, err := flowResolve(value, inputs, steps, "set"); err != nil {
		return nil, err
	}
	filled, _ := flowResolve(value, inputs, steps, releaseAt)
	return json.Marshal(filled)
}

func (f flowPlugins) call(ctx context.Context, run flowRun, frozen flowFrozen, step wire.FlowStep, steps []flowRunStep) (opsCall, string, error) {
	held, ok := flowFrozenOf(frozen.Steps, step.ID)
	if !ok || step.Tool == nil {
		return opsCall{}, wire.FlowReasonDependencyBlocked, nil
	}
	target, code, err := f.target(ctx, run.Owner, *step.Tool, held)
	if code != "" || err != nil {
		return opsCall{}, code, err
	}
	args, err := flowStepArgs(held, frozen.Plan.Inputs, steps, "")
	if err != nil {
		return opsCall{}, wire.FlowReasonStepFailed, nil
	}
	call := newOpsCall(run.Owner, "", "", "flow", args)
	call.setTool(target.service, target.tool, args)
	call.AddonVersion = target.at.install.Version
	return call, "", nil
}

func (f flowPlugins) read(ctx context.Context, run flowRun, frozen flowFrozen, ref wire.FlowTool, steps []flowRunStep) (json.RawMessage, string, error) {
	const blocked = wire.FlowReasonDependencyBlocked
	// The check does not say which step it belongs to: its tool and arguments do.
	i := slices.IndexFunc(frozen.Steps, func(held flowFrozenStep) bool {
		want, _ := flowArgs(ref.Args, frozen.Plan.Inputs, "")
		return held.Tool == ref.Name && string(held.Args) == string(want)
	})
	if i < 0 {
		return nil, blocked, nil
	}
	held := frozen.Steps[i]
	target, code, err := f.target(ctx, run.Owner, ref, held)
	switch {
	case code != "" || err != nil:
		return nil, code, err
	case target.digest != held.InstallDigest:
		return nil, wire.FlowReasonPluginChanged, nil
	case opsRisk(target.tool) != "read":
		return nil, blocked, nil
	}
	args, err := flowStepArgs(held, frozen.Plan.Inputs, steps, "")
	if err != nil {
		return nil, "", err
	}
	call := newOpsCall(run.Owner, "", "", "flow", args)
	call.setTool(target.service, target.tool, args)
	call.AddonVersion = target.at.install.Version
	// The answer comes back with the connection's secrets already removed.
	result, err := f.a.runOpsTool(ctx, call, target.service, target.tool, args, false)
	if err != nil {
		return nil, "", err
	}
	var body struct {
		IsError bool            `json:"isError"`
		Content json.RawMessage `json:"structuredContent"`
	}
	if err := json.Unmarshal(result, &body); err != nil || body.IsError {
		return nil, "", errors.New("check tool did not answer")
	}
	return body.Content, "", nil
}

// flowCheckedCall is one call on its way through prepare.
type flowCheckedCall struct {
	f       flowPlugins
	ctx     context.Context
	run     flowRun
	frozen  flowFrozenStep
	step    wire.FlowStep
	row     flowRunStep
	call    opsCall
	target  flowTool
	shown   opsStoredPreview
	consent *opsStoredPreview // what the step's own card showed, once answered
}

func (f flowPlugins) prepare(ctx context.Context, run flowRun, frozen flowFrozen, step wire.FlowStep, callID string) (flowSend, string, error) {
	var none flowSend
	held, ok := flowFrozenOf(frozen.Steps, step.ID)
	if !ok || step.Tool == nil {
		return none, wire.FlowReasonDependencyBlocked, nil
	}
	_, steps, err := f.a.flowStore().get(ctx, "", run.ID)
	if err != nil {
		return none, "", err
	}
	p := &flowCheckedCall{f: f, ctx: ctx, run: run, frozen: held, step: step}
	i := slices.IndexFunc(steps, func(row flowRunStep) bool { return row.CallID == callID })
	if i < 0 {
		return none, "", errFlowMissing
	}
	p.row = steps[i]
	if p.call, err = f.a.opsCalls().get(ctx, callID); err != nil {
		return none, "", err
	}
	var code string
	if p.target, code, err = f.target(ctx, run.Owner, *step.Tool, held); code != "" || err != nil {
		return none, code, err
	}
	// A step held to a price or a time is only protected while its tool is
	// still one that spends.
	spends := step.Tool.Cap != nil || step.Tool.MaxMinutes > 0 || held.Risk == "cost"
	if spends && opsRisk(p.target.tool) != "cost" {
		return none, wire.FlowReasonPluginChanged, nil
	}
	// The same frozen values and earlier results as when the call was recorded.
	unfilled, err := flowStepArgs(held, frozen.Plan.Inputs, steps, "")
	if err != nil || opsDigest(unfilled) != p.call.ArgsSHA {
		return none, wire.FlowReasonStepFailed, nil
	}
	releaseAt, release := "", int64(0)
	if step.Tool.MaxMinutes > 0 {
		at := flowMoment(f.a.flowNow()).Add(time.Duration(step.Tool.MaxMinutes) * time.Minute).Truncate(time.Minute)
		releaseAt, release = at.Format(time.RFC3339), at.UnixMilli()
	}
	args, err := flowStepArgs(held, frozen.Plan.Inputs, steps, releaseAt)
	if err != nil {
		return none, wire.FlowReasonStepFailed, nil
	}
	// Nothing timed is made without the time it is taken back at.
	if step.Tool.MaxMinutes > 0 && bytes.Equal(args, unfilled) {
		return none, wire.FlowReasonDependencyBlocked, nil
	}
	if code, err := p.consented(); code != "" || err != nil {
		return none, code, err
	}
	if code, err := p.preview(args); code != "" || err != nil {
		return none, code, err
	}
	ask, code, err := p.approval()
	if code != "" || err != nil {
		return none, code, err
	}
	// No card is shown for what could not be sent, and it is all checked again
	// after the answer.
	if code, err := p.limits(); code != "" || err != nil {
		return none, code, err
	}
	p.shown.FlowDigest = p.target.digest
	p.call.savePreview(p.shown)
	p.call.PreviewHash, p.call.AddonVersion, p.call.Risk = p.shown.PreviewHash, p.target.at.install.Version, opsRisk(p.target.tool)
	sealed := p.call
	sealed.ArgsCT = nil
	if err := f.a.retainAddonOpsArguments(ctx, &sealed, p.target.service, args); err != nil {
		return none, "", err
	}
	return flowSend{previewHash: p.shown.PreviewHash, preview: p.call.Preview, argsCT: sealed.ArgsCT, releaseAt: release, risk: p.call.Risk, version: p.call.AddonVersion,
		ask: ask, send: f.sender(p.call, p.row.StepID, p.target, args)}, "", nil
}

// consented reads the card of a step that was asked about on its own.
func (p *flowCheckedCall) consented() (string, error) {
	ids, err := p.f.a.opsCalls().listDecisions(p.ctx, p.call.ID)
	if err != nil || len(ids) == 0 {
		return "", err
	}
	var card opsStoredPreview
	if err := json.Unmarshal(p.call.Preview, &card); err != nil {
		return "", err
	}
	p.consent = &card
	// Changed again since the card: it takes a new one.
	if card.FlowDigest != p.target.digest || p.call.Risk != opsRisk(p.target.tool) {
		return wire.FlowReasonPluginChanged, nil
	}
	return "", nil
}

// preview asks the tool afresh what the call would do, at today's price.
func (p *flowCheckedCall) preview(args json.RawMessage) (string, error) {
	risk := opsRisk(p.target.tool)
	if risk == "read" {
		p.shown.Summary, p.shown.Lines, p.shown.PreviewHash = p.step.Label, []wire.LocalText{}, ext.OpsPreviewHash(p.target.tool.Name, args, nil)
		return "", nil
	}
	call := p.call
	call.Preview, call.ArgsSHA, call.AddonVersion = nil, opsDigest(args), p.target.at.install.Version
	shown, err := p.f.a.buildOpsPreview(p.ctx, call, p.target.service, p.target.tool, args, "", nil)
	switch {
	case err == nil:
		p.shown = shown
		return "", nil
	case p.ctx.Err() != nil:
		return "", p.ctx.Err()
	case risk == "cost":
		return wire.FlowReasonPriceUnknown, nil
	}
	return wire.FlowReasonDependencyBlocked, nil
}

// approval says whether this step needs a card of its own: the plugin changed
// since the confirmation, or the one who confirmed may not approve this
// connection.
func (p *flowCheckedCall) approval() (*flowAsk, string, error) {
	risk := opsRisk(p.target.tool)
	changed := p.target.digest != p.frozen.InstallDigest || risk != p.frozen.Risk
	if !changed && opsGate(p.target.service, p.target.tool, "flow", false, true) == opsRun {
		return nil, "", nil
	}
	approvers, err := p.f.a.opsApprovers(p.ctx, p.target.service, p.run.Owner)
	var refused mcpError
	if errors.As(err, &refused) {
		return nil, wire.FlowReasonDependencyBlocked, nil
	}
	if err != nil {
		return nil, "", err
	}
	if p.consent != nil {
		if !slices.Contains(approvers, p.call.DecidedBy) {
			return nil, wire.FlowReasonDependencyBlocked, nil
		}
		return nil, "", nil
	}
	if !changed && slices.Contains(approvers, p.run.ConfirmedBy) {
		return nil, "", nil
	}
	return &flowAsk{service: p.target.service, version: p.target.at.install.Version, risk: risk, approvers: approvers, changed: changed}, "", nil
}

// limits holds a cost call to its step and the run, and a delete call to what
// this run made.
func (p *flowCheckedCall) limits() (string, error) {
	switch opsRisk(p.target.tool) {
	case "cost":
		return p.budget()
	case "delete":
		return p.ownership()
	}
	return "", nil
}

func (p *flowCheckedCall) budget() (string, error) {
	compute, disk, traffic, ok := flowWorstCase(p.step.Tool.MaxMinutes, p.shown, p.run.Currency)
	if !ok {
		return wire.FlowReasonPriceUnknown, nil
	}
	spent, unknown, err := p.f.a.opsCalls().flowRunSpent(p.ctx, p.run.ID)
	if err != nil {
		return "", err
	}
	// A cost step whose result nobody knows is never made again.
	for attempt := 1; attempt < p.row.Attempt; attempt++ {
		if unknown[flows.StepKey(p.run.ID, p.row.Group, p.row.StepID, attempt)] {
			return wire.FlowReasonResultUnknown, nil
		}
	}
	worst := new(big.Int).Add(new(big.Int).Add(compute, disk), traffic)
	total := new(big.Int).Add(worst, big.NewInt(spent))
	// No card raises a limit; after one, the price may not exceed what it showed.
	if p.frozen.Cap == nil || worst.Cmp(big.NewInt(p.frozen.Cap.AmountMinor)) > 0 || total.Cmp(big.NewInt(p.run.CapMinor)) > 0 ||
		p.consent != nil && worst.Cmp(big.NewInt(p.consent.FlowWorst)) > 0 {
		return wire.FlowReasonOverBudget, nil
	}
	p.shown.FlowWorst = worst.Int64()
	return "", nil
}

// ownership lets a delete go only if every item was created by this run, or
// hangs on something that was. A security group the run only reused is left in
// place instead: it costs nothing and the next run takes it again.
func (p *flowCheckedCall) ownership() (string, error) {
	created, err := p.f.a.opsCalls().flowRunCreated(p.ctx, p.run.ID, p.target.service.ID)
	if err != nil {
		return "", err
	}
	own := map[flowCreated]bool{}
	for tool, items := range created {
		for _, item := range items {
			if slices.Contains(p.target.at.manifest.Tools[tool].Creates, item.Kind) {
				own[item] = true
			}
		}
	}
	var deletes, kept []wire.OpsPreviewItem
	for _, item := range p.shown.Deletes {
		mine := own[flowCreated{Kind: item.Kind, ID: item.ID}]
		switch {
		case item.ID == "":
			return wire.FlowReasonTargetNotOwned, nil
		case mine:
		case item.Kind == flowKindIP && own[flowCreated{Kind: flowKindServer, ID: item.ParentID}]:
		case item.Kind == flowKindSnapshot && item.Auto && own[flowCreated{Kind: flowKindDisk, ID: item.ParentID}]:
		case item.Kind == flowKindSecurityGroup:
			kept = append(kept, item)
			continue
		default:
			return wire.FlowReasonTargetNotOwned, nil
		}
		deletes = append(deletes, item)
	}
	limit := p.step.Tool.Deletes
	if limit == nil || len(deletes) > limit.Max || slices.ContainsFunc(deletes, func(item wire.OpsPreviewItem) bool {
		return !slices.Contains(limit.Kinds, item.Kind)
	}) {
		return wire.FlowReasonTargetNotOwned, nil
	}
	// The card of this step listed what may go: nothing is added after it.
	if p.consent != nil && slices.ContainsFunc(deletes, func(item wire.OpsPreviewItem) bool {
		return !slices.ContainsFunc(p.consent.Deletes, func(shown wire.OpsPreviewItem) bool { return shown.ID == item.ID })
	}) {
		return wire.FlowReasonTargetNotOwned, nil
	}
	if len(kept) > 0 {
		ids := map[string]bool{}
		for _, item := range kept {
			ids[item.ID] = true
		}
		if p.shown.VendorFields, err = flowWithout(p.shown.VendorFields, ids); err != nil {
			return "", err
		}
		// Named some other way it could still be deleted: then nothing is sent.
		if flowNames(p.shown.VendorFields, ids) {
			return wire.FlowReasonTargetNotOwned, nil
		}
		p.shown.Deletes, p.shown.KeepsFree = deletes, append(p.shown.KeepsFree, kept...)
	}
	return "", nil
}

// flowWithout takes the ids out of every list in what the plugin is handed back
// with the call, so nothing it was told to leave stays on a list to delete.
func flowWithout(raw json.RawMessage, ids map[string]bool) (json.RawMessage, error) {
	if len(raw) == 0 {
		return raw, nil
	}
	value, err := flowDecode(raw)
	if err != nil {
		return nil, err
	}
	var strip func(any) any
	strip = func(node any) any {
		switch node := node.(type) {
		case map[string]any:
			for key, item := range node {
				node[key] = strip(item)
			}
		case []any:
			out := []any{}
			for _, item := range node {
				object, _ := item.(map[string]any)
				id, _ := object["id"].(string)
				if text, ok := item.(string); ok {
					id = text
				}
				if !ids[id] {
					out = append(out, strip(item))
				}
			}
			return out
		}
		return node
	}
	return json.Marshal(strip(value))
}

// flowNames reports whether one of the ids is still a string value anywhere.
func flowNames(raw json.RawMessage, ids map[string]bool) bool {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	for {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		// A key never equals an id, so every string may be looked at.
		if text, ok := token.(string); ok && ids[text] {
			return true
		}
	}
}

// sender sends the checked call and records what came of it. It is run once,
// after the call was marked as running.
func (f flowPlugins) sender(call opsCall, stepID string, target flowTool, args json.RawMessage) func(context.Context, int64) error {
	return func(ctx context.Context, sentAt int64) error {
		call.Status, call.FlowSentAt = "running", sentAt
		var raw json.RawMessage
		var callErr error
		if ctx.Err() != nil {
			callErr = flowUnsent(call, ctx.Err())
		} else {
			raw, callErr = f.a.runOpsTool(ctx, call, target.service, target.tool, args, false)
		}
		// Before the result, so what tells of the failure can quote it.
		f.a.logFlowToolError(context.WithoutCancel(ctx), call.FlowRunID, stepID, raw, callErr)
		var err error
		for range flowSettleTries {
			// The answer exists only here: a failed write is tried again.
			if err = f.a.settleFlowCall(ctx, call.ID, raw, callErr); err == nil {
				return nil
			}
		}
		return err
	}
}

// logFlowToolError keeps what the tool said went wrong in the run's log. The
// call's own record does not depend on it.
func (a *App) logFlowToolError(ctx context.Context, runID, stepID string, raw json.RawMessage, callErr error) {
	var body struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		Structured json.RawMessage `json:"structuredContent"`
	}
	_ = json.Unmarshal(raw, &body)
	var said []string
	if body.IsError {
		for _, part := range body.Content {
			said = append(said, part.Text)
		}
		if strings.Join(said, "") == "" {
			said = []string{string(body.Structured)}
		}
	} else if callErr != nil {
		said = []string{callErr.Error()}
	}
	text := strings.TrimSpace(strings.Join(said, "\n"))
	if text == "" {
		return
	}
	err := a.flowStore().update(ctx, runID, a.flowNow(), func(t *flowTx) error {
		t.events = append(t.events, wire.FlowEvent{StepID: stepID, Level: flowLogOutput, Text: flowOutputEnd(redact.String(text))})
		return nil
	})
	if err != nil {
		a.warnFlow("A flow tool's error was not logged", runID, err)
	}
}

// flowAsk is a step that waits for its own card.
type flowAsk struct {
	service   mcpService
	risk      string
	version   string
	approvers []string
	changed   bool // the plugin changed: the run pauses until the answer
}

// askFlowCall turns an unsent call into one waiting for consent, under the
// run's lock.
func (a *App) askFlowCall(t *flowTx, callID string, send flowSend) ([]AgentDecision, error) {
	call, err := lockOpsCallTx(t.ctx, t.db, callID)
	if err != nil || call.Status != "confirmed" {
		return nil, err
	}
	var preview opsStoredPreview
	if err := json.Unmarshal(send.preview, &preview); err != nil {
		return nil, err
	}
	call.Status, call.ExpiresAt = "awaiting_confirmation", t.now+opsApprovalTTL.Milliseconds()
	call.Preview, call.PreviewHash, call.Risk = send.preview, send.previewHash, send.ask.risk
	call.AddonVersion = send.ask.version
	call.ApproverKind = "admin"
	if len(send.ask.approvers) == 1 && send.ask.approvers[0] == call.Member {
		call.ApproverKind = "self"
	}
	if err := updateFlowAskTx(t.ctx, t.db, call); err != nil {
		return nil, err
	}
	if send.ask.changed {
		t.pause(wire.FlowReasonPluginChanged)
	}
	return a.insertOpsCardsTx(t.ctx, t.db, call, send.ask.service, preview, send.ask.approvers)
}

// answerFlowCall records consent for a step of a run. It never sends: the
// engine checks the step again and sends it, or not.
func (a *App) answerFlowCall(ctx context.Context, call opsCall, actor, previewHash string, reject bool) (opsCall, error) {
	status, answer := "confirmed", "confirm"
	if reject {
		status, answer = "rejected", "reject"
	} else if previewHash != call.PreviewHash {
		return call, mcpFailure("ops_preview_stale", "")
	}
	now := mcpNow()
	claimed, err := a.claimOpsCall(ctx, call, actor, answer, status, now)
	if err != nil {
		return call, err
	}
	if !claimed {
		return call, mcpFailure("ops_call_settled", "")
	}
	call.Status, call.DecidedBy, call.DecidedAt = status, actor, now
	a.eachOpsCard(ctx, call.ID, a.broadcastDecision)
	a.emitOpsSettlement(context.WithoutCancel(ctx), call.ID)
	return call, a.wakeFlowCall(ctx, call)
}

// wakeFlowCall lets a run know its call's card has ended, however it did. A run
// paused only to wait for that card goes on, and what came of the call decides
// the step. It records nothing about the step itself.
func (a *App) wakeFlowCall(ctx context.Context, call opsCall) error {
	if call.Via != "flow" {
		return nil
	}
	err := a.flowStore().update(context.WithoutCancel(ctx), call.FlowRunID, a.flowNow(), func(t *flowTx) error {
		_, row, ok := flowCurrentStep(t.frozen.Definition, t.steps)
		if ok && row.CallID == call.ID && t.run.State == wire.FlowRunPaused && t.run.Code == wire.FlowReasonPluginChanged {
			t.resume()
		}
		t.lookAtOnce()
		return nil
	})
	if errors.Is(err, errFlowMissing) {
		return nil
	}
	a.kickSA(flowRunsJob)
	return err
}

// warnFlowWake is wakeFlowCall where the call is already settled: the run's own
// next look finds it if this fails.
func (a *App) warnFlowWake(ctx context.Context, call opsCall) {
	if err := a.wakeFlowCall(ctx, call); err != nil {
		a.warnFlow("A flow run was not told its card ended", call.FlowRunID, err, zap.String("call", call.ID))
	}
}
