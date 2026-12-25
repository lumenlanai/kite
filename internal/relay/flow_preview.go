package relay

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

// flowFrozenStep is one step of flowFrozen, found by Group and StepID.
type flowFrozenStep struct {
	Group         string `json:"group"`
	StepID        string `json:"stepId"`
	InstallID     string `json:"installId,omitempty"`
	InstallDigest string `json:"installDigest,omitempty"`
	ServiceID     string `json:"serviceId,omitempty"`
	BindingEpoch  string `json:"bindingEpoch,omitempty"`
	Tool          string `json:"tool,omitempty"`
	Risk          string `json:"risk"`
	// Args has the inputs filled in and keeps $from and $releaseAt, which are
	// only known when the step is sent.
	Args       json.RawMessage       `json:"args,omitempty"`
	Cap        *wire.Money           `json:"cap,omitempty"`
	MaxMinutes int                   `json:"maxMinutes,omitempty"`
	Deletes    []wire.OpsPreviewItem `json:"deletes,omitempty"`
	Script     *wire.FlowScript      `json:"script,omitempty"`

	// DeleteLimit is what the flow says a step may delete.
	DeleteLimit *wire.FlowDeletes `json:"deleteLimit,omitempty"`
}

type flowPreview struct {
	a      *App
	ctx    context.Context
	owner  string
	now    time.Time
	def    wire.FlowDefinition
	index  *pluginIndex
	states map[string]wire.PluginDependency
	inputs map[string]string
	out    flowFrozen
	// The exact sums of every priced step.
	compute, disk, traffic int64
	probed                 map[string]bool
}

// flowNext is where the reader can go to clear a blocker.
func flowNext(kind string, params ...string) *wire.FlowBlockerNext {
	next := &wire.FlowBlockerNext{Kind: kind}
	for i := 0; i+1 < len(params); i += 2 {
		if next.Params == nil {
			next.Params = map[string]string{}
		}
		next.Params[params[i]] = params[i+1]
	}
	return next
}

// flowSentence is one sentence in both languages; name fills {name} in each.
func flowSentence(key string, name wire.LocalText) wire.LocalText {
	in := func(locale agenttext.Locale, value string) string {
		return strings.TrimSpace(agenttext.T(locale, key, agenttext.P{"name": value}))
	}
	return wire.LocalText{ZH: in(agenttext.ZH, name.ZH), EN: in(agenttext.EN, name.EN)}
}

func (p *flowPreview) block(step, code string, reason wire.LocalText, next *wire.FlowBlockerNext) {
	p.out.Plan.Blockers = append(p.out.Plan.Blockers, wire.FlowBlocker{StepID: step, Code: code,
		Reason: reason, Next: next})
}

// previewFlow checks everything that would make a run fail before it is asked
// for. It reads only: no write, cost or delete tool is called.
func (a *App) previewFlow(ctx context.Context, owner string, in wire.RunInput) (flowFrozen, error) {
	ctx = withPluginIndex(ctx)
	if in.Inputs == nil {
		in.Inputs = map[string]string{}
	}
	store := a.flowDefs()
	f, err := store.flow(ctx, owner, in.FlowID)
	if err != nil {
		return flowFrozen{}, err
	}
	if in.Version == 0 {
		in.Version = f.Version
	}
	version, err := store.version(ctx, f.ID, in.Version, true)
	if err != nil {
		return flowFrozen{}, err
	}
	def := version.Definition
	label, err := flowInputs(def, in.Inputs)
	if err != nil {
		return flowFrozen{}, err
	}
	index, err := a.pluginIndexFor(ctx, owner)
	if err != nil {
		return flowFrozen{}, err
	}
	p := &flowPreview{a: a, ctx: ctx, owner: owner, now: flowMoment(a.flowNow()), def: def, index: index, inputs: in.Inputs, probed: map[string]bool{},
		out: flowFrozen{App: f.App, Definition: def,
			Latest: f.Version, Plan: wire.FlowPlan{FlowID: f.ID, Version: in.Version, Inputs: in.Inputs, Asks: []wire.FlowAsk{}, Steps: []wire.FlowPlanStep{},
				Keeps: []wire.LocalText{}, Blockers: []wire.FlowBlocker{}}}}
	if p.states, err = a.flowDependencies(ctx, owner, def); err != nil {
		return flowFrozen{}, err
	}
	active, err := store.activeRun(ctx, owner, f.ProductID, f.Kind)
	if err != nil {
		return flowFrozen{}, err
	}
	if active != nil {
		p.block("", wire.FlowErrRunActive, flowSentence("flow.blocker.run_active", wire.LocalText{ZH: active.VersionLabel, EN: active.VersionLabel}),
			flowNext("open_run", "runId", active.RunID))
	}
	for _, check := range def.Preflight {
		if err := p.preflight(check); err != nil {
			return flowFrozen{}, err
		}
	}
	for _, group := range []struct {
		name  string
		steps []wire.FlowStep
	}{{wire.FlowGroupSteps, def.Steps}, {wire.FlowGroupUndo, def.Undo}, {wire.FlowGroupAlways, def.Always}} {
		for _, step := range group.steps {
			if err := p.step(group.name, step); err != nil {
				return flowFrozen{}, err
			}
		}
	}
	p.budget()
	succeeded, released, err := store.succeeded(ctx, owner, f, label)
	if err != nil {
		return flowFrozen{}, err
	}
	p.out.Plan.ReleasedBefore = released
	if succeeded != 0 && succeeded != in.Version {
		older, err := store.version(ctx, f.ID, succeeded, true)
		if err != nil {
			return flowFrozen{}, err
		}
		diff := diffFlowVersions(older, version)
		p.out.Plan.Diff = &diff
	}
	if succeeded != 0 {
		changes := 0
		if diff := p.out.Plan.Diff; diff != nil {
			changes = len(diff.Steps) + len(diff.Scripts)
		}
		p.out.Changes = &changes
	}
	if p.out.Plan.PlanDigest, err = p.out.digest(); err != nil {
		return flowFrozen{}, err
	}
	grant, err := a.matchFlowGrant(ctx, owner, p.out)
	p.out.Plan.GrantMatched = grant != nil
	return p.out, err
}

// digest covers what the user agrees to. A price enters it through the limits
// only: a quote and the lines that word it move while the limit holds.
func (f flowFrozen) digest() (string, error) {
	f.Plan.PlanDigest, f.Plan.Diff, f.Plan.ReleasedBefore, f.Plan.GrantMatched, f.Changes = "", nil, false, false, nil
	f.Plan.Asks = slices.Clone(f.Plan.Asks)
	for i, ask := range f.Plan.Asks {
		if ask.Preview != nil {
			shown := *ask.Preview
			shown.Quote, shown.PreviewHash = nil, ""
			if ask.Risk == "cost" {
				shown.Lines = nil
			}
			f.Plan.Asks[i].Preview = &shown
		}
	}
	f.RequestedBy, f.Names = wire.OpsActor{}, nil
	raw, err := json.Marshal(f)
	return opsDigest(raw), err
}

// flowInputs checks the values given for a run and returns the version label.
func flowInputs(def wire.FlowDefinition, values map[string]string) (label string, err error) {
	refused := flowRefusal(wire.FlowErrInvalid)
	known := map[string]bool{}
	for _, input := range def.Inputs {
		known[input.ID] = true
		value := values[input.ID]
		// A pattern is matched against the whole value.
		match, _ := regexp.MatchString("^(?:"+input.Pattern+")$", value)
		if value == "" || len(value) > 64 || input.Pattern != "" && !match || redact.HasSecret([]byte(value)) {
			refused.Problems = append(refused.Problems, wire.FlowProblem{Field: "inputs." + input.ID, Code: "invalid"})
		}
		if input.Role == "version" {
			label = value
		}
	}
	for id := range values {
		if !known[id] {
			refused.Problems = append(refused.Problems, wire.FlowProblem{Field: "inputs." + id, Code: "not_allowed"})
		}
	}
	if len(refused.Problems) > 0 {
		return "", refused
	}
	return label, nil
}

// flowDependencies judges each plugin the flow calls the way an app's
// dependencies are judged.
func (a *App) flowDependencies(ctx context.Context, owner string, def wire.FlowDefinition) (map[string]wire.PluginDependency, error) {
	var needs []addon.Dependency
	for _, tool := range flowToolRefs(def) {
		i := slices.IndexFunc(needs, func(d addon.Dependency) bool { return d.Plugin == tool.Plugin })
		if i < 0 {
			i, needs = len(needs), append(needs, addon.Dependency{Plugin: tool.Plugin})
		}
		needs[i].Tools = append(needs[i].Tools, tool.Name)
	}
	manifest := &addon.Manifest{}
	manifest.Dependencies = needs
	states, _, err := a.dependencyStatesFrom(ctx, owner, manifest, 0)
	out := map[string]wire.PluginDependency{}
	for _, state := range states {
		out[state.Plugin] = state
	}
	return out, err
}

func flowToolRefs(def wire.FlowDefinition) (out []wire.FlowTool) {
	checked := func(c *wire.FlowCheck) {
		if c != nil && c.Tool != nil {
			out = append(out, *c.Tool)
		}
	}
	for _, p := range def.Preflight {
		checked(&p.Check)
	}
	for _, step := range slices.Concat(def.Steps, def.Undo, def.Always) {
		if step.Tool != nil {
			out = append(out, *step.Tool)
		}
		checked(step.Check)
		if step.Hold != nil {
			checked(step.Hold.While)
		}
	}
	return out
}

// flowTarget is an installed tool a step can call now.
type flowTarget struct {
	at   pluginAt
	tool mcpCatalogTool
}

// target finds the tool, or says what stands in the way of calling it.
func (p *flowPreview) target(step string, ref wire.FlowTool) (flowTarget, bool, error) {
	var out flowTarget
	state := p.states[ref.Plugin]
	name := state.Name
	if name == (wire.LocalText{}) {
		name = wire.LocalText{ZH: ref.Plugin, EN: ref.Plugin}
	}
	at, installed := p.index.choose(ref.Plugin, 0)
	// A site that keeps a tool to itself cannot run the step, connected or not.
	if installed && p.a.addonToolInternal(p.ctx, at.service, ref.Name) {
		p.block(step, "site_unsupported", flowSentence("flow.blocker.site_unsupported", wire.LocalText{}), flowNext("enter_address"))
		return out, false, nil
	}
	if state.State != "ready" {
		kind, who, next := "unavailable", name, "open_plugin"
		switch state.State {
		case "missing", "not_in_catalog", "untrusted":
			kind, next = "not_installed", "install_plugin"
		case "not_connected":
			kind, next = "not_connected", "connect"
		case "outdated":
			kind, next = "outdated", "update_plugin"
		case "machine_offline":
			kind, who, next = "offline", wire.LocalText{ZH: state.MachineName, EN: state.MachineName}, "bring_online"
		}
		p.block(step, wire.FlowReasonDependencyBlocked, flowSentence("flow.blocker."+kind, who), flowNext(next, "plugin", ref.Plugin, "installId", state.InstallID))
		return out, false, nil
	}
	rows, err := p.a.callableTools(p.ctx, p.index, at)
	if err != nil {
		return out, false, err
	}
	row, ok := rows[ref.Name]
	if !ok {
		p.block(step, wire.FlowReasonDependencyBlocked, flowSentence("flow.blocker.unavailable", name),
			flowNext("open_plugin", "plugin", ref.Plugin, "installId", at.install.ID))
		return out, false, nil
	}
	out = flowTarget{at: at, tool: p.a.opsCurrentToolRisk(at.service, row)}
	// A run is judged as an unattended agent, so a switched off ability is off.
	if opsGate(at.service, out.tool, "flow", false, true) == opsDeny {
		p.block(step, wire.FlowReasonPolicyDenied, flowSentence("flow.blocker.permission_off", wire.LocalText{}),
			flowNext("change_permission", "serviceId", at.service.ID))
		return out, false, nil
	}
	return out, true, nil
}

// use records the installed tool a step is held to.
func (p *flowPreview) use(frozen *flowFrozenStep, target flowTarget) error {
	install, service := target.at.install, target.at.service
	frozen.InstallID, frozen.InstallDigest = install.ID, install.Version+":"+install.ManifestSHA256
	frozen.ServiceID, frozen.Risk = service.ID, opsRisk(target.tool)
	if service.AuthKind == "none" {
		return nil
	}
	binding, err := p.a.mcpReadBinding(p.ctx, service.ID, p.owner)
	if err != nil {
		return err
	}
	frozen.BindingEpoch = opsDigest([]byte(binding.ItemID), []byte(binding.CredentialRef), []byte(binding.MethodID))
	return nil
}

// reading is the tool of a check: it has to be read-only now, whatever it was
// when the flow was saved.
func (p *flowPreview) reading(label wire.LocalText, ref wire.FlowTool, frozen *flowFrozenStep) (flowTarget, bool, error) {
	frozen.Tool = ref.Name
	frozen.Args, _ = flowArgs(ref.Args, p.inputs, "")
	target, ok, err := p.target(frozen.StepID, ref)
	if err != nil || !ok {
		return target, false, err
	}
	if err := p.use(frozen, target); err != nil {
		return target, false, err
	}
	if frozen.Risk != "read" {
		p.block(frozen.StepID, wire.FlowReasonDependencyBlocked, flowSentence("flow.blocker.not_read_only", label), flowNext("edit_flow"))
		return target, false, nil
	}
	return target, true, nil
}

// flowArgs fills in the inputs. Without a release time the marker stays, and so
// does every $from: ready reports that nothing is left to fill in.
func flowArgs(raw json.RawMessage, inputs map[string]string, releaseAt string) (json.RawMessage, bool) {
	var value any = map[string]any{}
	if len(raw) > 0 {
		var err error
		if value, err = flowDecode(raw); err != nil {
			return raw, false
		}
	}
	filled, missing := flowResolve(value, inputs, nil, releaseAt)
	out, err := json.Marshal(filled)
	return out, missing == nil && err == nil
}

// preview asks the tool what a call would do. The call is never stored or sent.
func (p *flowPreview) preview(target flowTarget, args json.RawMessage) (opsStoredPreview, error) {
	call := newOpsCall(p.owner, "", "", "flow", args)
	call.setTool(target.at.service, target.tool, args)
	call.AddonVersion = target.at.install.Version
	return p.a.buildOpsPreview(p.ctx, call, target.at.service, target.tool, args, "", nil)
}

// failed turns a refused preview into a blocker.
func (p *flowPreview) failed(step wire.FlowStep, target flowTarget, err error) {
	code, field := mcpFailureCode(err), ""
	var problem addonProblem
	if errors.As(err, &problem) {
		code, field = problem.Code, problem.Field
	}
	connect := flowNext("connect", "installId", target.at.install.ID)
	kind, next := "step_blocked", flowNext("open_plugin", "installId", target.at.install.ID)
	switch code {
	case "mcp_binding_required", "mcp_binding_expired", "mcp_credential_gone", "mcp_access_revoked":
		kind, next = "reconnect", connect
	case "ops_permission_denied", "credential_rejected":
		kind, next = "account_permission", connect
	case "server_sold_out":
		code, kind, next = "sold_out", "sold_out", flowNext("change_spec")
	case "server_insufficient_balance", "server_quota_exceeded":
		kind, next = "balance", connect
	case "server_billing_unknown":
		code, kind, next = wire.FlowReasonPriceUnknown, "price_unknown", flowNext("change_spec")
	case "mcp_input_invalid":
		kind, next = "setting", flowNext("edit_flow", "field", field)
	case "not_found":
		code, kind, next = "resource_missing", "missing", flowNext("edit_flow")
	default:
		code = wire.FlowReasonDependencyBlocked
	}
	// "label: reason", and the setting at fault when there is one.
	label, reason := flowSentence("flow.blocker.labelled", step.Label), flowSentence("flow.blocker."+kind, wire.LocalText{})
	if field != "" {
		at := flowSentence("flow.blocker.field", wire.LocalText{ZH: field, EN: field})
		reason = wire.LocalText{ZH: reason.ZH + at.ZH, EN: reason.EN + at.EN}
	}
	space := ""
	if label.EN != "" {
		space = " "
	}
	p.block(step.ID, code, wire.LocalText{ZH: label.ZH + reason.ZH, EN: label.EN + space + reason.EN}, next)
}

func (p *flowPreview) step(group string, step wire.FlowStep) error {
	frozen := flowFrozenStep{Group: group, StepID: step.ID, Risk: "read"}
	defer func() {
		p.out.Steps = append(p.out.Steps, frozen)
		p.out.Plan.Steps = append(p.out.Plan.Steps, wire.FlowPlanStep{StepID: step.ID, Label: step.Label, Kind: step.Kind, Risk: frozen.Risk})
	}()
	check := step.Check
	if step.Hold != nil {
		check = step.Hold.While
		if _, public := flowAddress(step.Hold.Address, p.inputs); len(step.Hold.Address) != 0 && !public {
			p.block(step.ID, "address_invalid", flowSentence("flow.blocker.address_invalid", wire.LocalText{}), flowNext("edit_flow"))
		}
	}
	p.name(flowStepTool(step))
	switch {
	case check != nil:
		if check.Tool != nil {
			_, _, err := p.reading(step.Label, *check.Tool, &frozen)
			return err
		}
		return nil
	case step.Entry != nil:
		p.entry(step, &frozen)
		return nil
	case step.Tool == nil:
		return nil
	}
	tool := *step.Tool
	frozen.Tool, frozen.Cap, frozen.MaxMinutes = tool.Name, tool.Cap, tool.MaxMinutes
	frozen.DeleteLimit = tool.Deletes
	frozen.Args, _ = flowArgs(tool.Args, p.inputs, "")
	definition, _ := p.a.flowTools(p.index)(tool.Plugin, tool.Name)
	frozen.Risk = definition.Risk
	target, ok, err := p.target(step.ID, tool)
	if err != nil || !ok {
		return err
	}
	if err := p.use(&frozen, target); err != nil {
		return err
	}
	service := target.at.service
	if frozen.Risk == "read" {
		return nil
	}
	ask := wire.FlowAsk{StepID: step.ID, Label: step.Label, Risk: frozen.Risk, ServiceName: p.a.withServiceLabel(p.ctx, service).DisplayName, Deletes: tool.Deletes}
	approvers, err := p.a.opsApprovers(p.ctx, service, p.owner)
	if err != nil && mcpFailureCode(err) != "ops_not_approver" {
		return err
	}
	ask.Separate = !slices.Contains(approvers, p.owner)
	releaseAt := ""
	if tool.MaxMinutes > 0 {
		releaseAt = p.now.Add(time.Duration(tool.MaxMinutes) * time.Minute).UTC().Truncate(time.Minute).Format(time.RFC3339)
	}
	args, ready := flowArgs(tool.Args, p.inputs, releaseAt)
	var shown opsStoredPreview
	if ready {
		if shown, err = p.preview(target, args); err != nil {
			p.failed(step, target, err)
		} else {
			ask.Preview = &shown.OpsPreview
			frozen.Deletes = shown.Deletes
			for _, kept := range slices.Concat(shown.KeepsBilled, shown.KeepsFree) {
				p.out.Plan.Keeps = append(p.out.Plan.Keeps, wire.LocalText{ZH: kept.Name, EN: kept.Name})
			}
		}
	}
	switch frozen.Risk {
	case "cost":
		// A step whose price can't be read before it runs can't be agreed to.
		if !ready || ask.Preview != nil {
			if ask.Cap = p.price(step, shown); ask.Cap != nil {
				frozen.Cap = ask.Cap
			}
		}
	case "delete":
		// What is named only by an earlier step is checked before it is sent.
		switch {
		case tool.Deletes == nil:
			p.block(step.ID, "delete_exceeds", flowSentence("flow.blocker.delete_unbounded", step.Label), flowNext("edit_flow"))
		case len(shown.Deletes) > tool.Deletes.Max || slices.ContainsFunc(shown.Deletes, func(item wire.OpsPreviewItem) bool {
			return !slices.Contains(tool.Deletes.Kinds, item.Kind)
		}):
			p.block(step.ID, "delete_exceeds", flowSentence("flow.blocker.delete_exceeds", step.Label), flowNext("edit_flow"))
		}
	}
	p.out.Plan.Asks = append(p.out.Plan.Asks, ask)
	return nil
}

// name keeps what a plugin is called, for the notices written while a run is
// locked and nothing else can be read.
func (p *flowPreview) name(tool *wire.FlowTool) {
	if tool == nil {
		return
	}
	if name, found := p.a.findPluginName(p.ctx, p.index, tool.Plugin); found {
		if p.out.Names == nil {
			p.out.Names = map[string]wire.LocalText{}
		}
		p.out.Names[tool.Plugin] = name
	}
}

// flowStepTool is the plugin tool a step works through, its own or the one it reads.
func flowStepTool(step wire.FlowStep) *wire.FlowTool {
	switch {
	case step.Check != nil:
		return step.Check.Tool
	case step.Hold != nil && step.Hold.While != nil:
		return step.Hold.While.Tool
	}
	return step.Tool
}

// flowWorstCase is the most a cost step can spend: the highest hourly price and
// the disk for its whole time plus ten minutes, and traffic at full bandwidth
// with a tenth to spare. Anything not quoted is unknown, never zero.
func flowWorstCase(maxMinutes int, shown opsStoredPreview, currency string) (compute, disk, traffic *big.Int, ok bool) {
	quote := shown.Quote
	compute, disk, traffic = new(big.Int), new(big.Int), new(big.Int)
	if maxMinutes == 0 {
		if quote == nil || quote.Per != "" && quote.Per != "once" || quote.Unit.Currency != currency || quote.Unit.AmountMinor <= 0 {
			return nil, nil, nil, false
		}
		return compute.SetInt64(quote.Unit.AmountMinor), disk, traffic, true
	}
	if quote == nil || quote.MaxPerHour == nil || quote.MaxPerHour.Currency != currency || quote.MaxPerHour.AmountMinor <= 0 ||
		quote.Traffic == nil || shown.ServerQuote == nil || shown.ServerQuote.Prices.Currency != currency {
		return nil, nil, nil, false
	}
	diskPerHour, parsed := new(big.Rat).SetString(shown.ServerQuote.Prices.DiskPerHour.String())
	bandwidth, perGB := quote.Traffic.BandwidthMbps, quote.Traffic.UnitPerGB
	if !parsed || diskPerHour.Sign() <= 0 || bandwidth < 0 || bandwidth > 0 && (perGB.Currency != currency || perGB.AmountMinor <= 0) {
		return nil, nil, nil, false
	}
	minutes := int64(maxMinutes + 10)
	hours := big.NewRat(minutes, 60)
	compute = flowRoundUp(new(big.Rat).Mul(big.NewRat(quote.MaxPerHour.AmountMinor, 1), hours))
	disk = flowRoundUp(new(big.Rat).Mul(diskPerHour.Mul(diskPerHour, big.NewRat(100, 1)), hours))
	// Mbps × seconds ÷ 8 is megabytes, ÷ 1000 gigabytes, × 1.1.
	traffic = flowRoundUp(new(big.Rat).Mul(new(big.Rat).SetFrac(new(big.Int).Mul(big.NewInt(int64(bandwidth)), big.NewInt(minutes*60*11)),
		big.NewInt(8*1000*10)), big.NewRat(perGB.AmountMinor, 1)))
	return compute, disk, traffic, true
}

// price adds a cost step's worst case to the plan.
func (p *flowPreview) price(step wire.FlowStep, shown opsStoredPreview) *wire.Money {
	tool, currency := *step.Tool, p.def.Limits.Cost.Currency
	unknown := func() *wire.Money {
		p.block(step.ID, wire.FlowReasonPriceUnknown, flowSentence("flow.blocker.step_price_unknown", step.Label), flowNext("change_spec"))
		return nil
	}
	compute, disk, traffic, ok := flowWorstCase(tool.MaxMinutes, shown, currency)
	if !ok {
		return unknown()
	}
	if tool.MaxMinutes != 0 {
		if shown.Quote.Traffic.BandwidthMbps > 0 {
			p.out.Plan.Cap.TrafficBasis = flowSentence("flow.blocker.traffic_basis", wire.LocalText{})
		}
		p.out.Plan.Cap.MaxMinutes = max(p.out.Plan.Cap.MaxMinutes, tool.MaxMinutes)
		p.clock(step, shown.Quote.VendorTime)
	}
	// A price too large to hold is not a price: nothing wraps around.
	sum := new(big.Int).Add(new(big.Int).Add(compute, disk), traffic)
	if !new(big.Int).Add(sum, big.NewInt(p.compute+p.disk+p.traffic)).IsInt64() {
		return unknown()
	}
	total := &wire.Money{AmountMinor: sum.Int64(), Currency: currency}
	p.compute, p.disk, p.traffic = p.compute+compute.Int64(), p.disk+disk.Int64(), p.traffic+traffic.Int64()
	if tool.Cap == nil || total.AmountMinor > tool.Cap.AmountMinor {
		p.overBudget(step.ID, flowSentence("flow.blocker.over_budget", step.Label))
		return total
	}
	total.AmountMinor = flowWithMargin(total.AmountMinor, tool.Cap.AmountMinor)
	return total
}

func flowRoundUp(value *big.Rat) *big.Int {
	quotient, rest := new(big.Int).QuoRem(value.Num(), value.Denom(), new(big.Int))
	if rest.Sign() > 0 {
		quotient.Add(quotient, big.NewInt(1))
	}
	return quotient
}

func (p *flowPreview) overBudget(step string, reason wire.LocalText) {
	p.block(step, wire.FlowReasonOverBudget, reason, flowNext("change_spec"))
}

// clock: a release time is computed here and kept by the vendor.
func (p *flowPreview) clock(step wire.FlowStep, vendorTime string) {
	at, err := time.Parse(time.RFC3339, vendorTime)
	if err == nil && at.Sub(p.now).Abs() > 2*time.Minute {
		p.block(step.ID, "clock_skew", flowSentence("flow.blocker.clock_skew", wire.LocalText{}),
			flowNext("contact_admin"))
	}
}

func (p *flowPreview) budget() {
	currency := p.def.Limits.Cost.Currency
	money := func(amount int64) wire.Money { return wire.Money{AmountMinor: amount, Currency: currency} }
	total := p.compute + p.disk + p.traffic
	limits := &p.out.Plan.Cap
	// The total is what the run is held to; the parts are the estimate under it.
	limits.Total, limits.Compute, limits.Disk, limits.Traffic = money(flowWithMargin(total, p.def.Limits.Cost.AmountMinor)),
		money(p.compute), money(p.disk), money(p.traffic)
	if total > p.def.Limits.Cost.AmountMinor {
		p.overBudget("", flowSentence("flow.blocker.total_over_budget", wire.LocalText{}))
	}
}

func (a *App) postFlowPreview(c *gin.Context) {
	owner, ok := a.mcpWebActor(c, true)
	var in wire.RunInput
	if !ok || !decodeFlowBody(c, &in) {
		return
	}
	in.FlowID = c.Param("id")
	frozen, err := a.previewFlow(c.Request.Context(), owner, in)
	if err != nil {
		writeFlowError(c, err)
		return
	}
	c.JSON(http.StatusOK, frozen.Plan)
}
