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
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

// flowFrozen is what a confirmation freezes: the plan the user sees and what
// each step is held to when it is sent. It is app_flow_runs.plan.
type flowFrozen struct {
	Plan             wire.FlowPlan    `json:"plan"`
	Product          wire.FlowProduct `json:"product"`
	Kind             string           `json:"kind"`
	VersionLabel     string           `json:"versionLabel,omitempty"`
	DefinitionDigest string           `json:"definitionDigest"`
	// Minutes is the run's time limit; a run also ends ten minutes before its
	// release time.
	Minutes int              `json:"minutes"`
	Steps   []flowFrozenStep `json:"steps"`
}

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
}

// readFlowFrozen reads app_flow_runs.plan back for the checks made before a
// step is sent.
func readFlowFrozen(raw []byte) (flowFrozen, error) {
	var out flowFrozen
	err := json.Unmarshal(raw, &out)
	return out, err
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

func (p *flowPreview) block(step, code, zh, en string, next *wire.FlowBlockerNext) {
	p.out.Plan.Blockers = append(p.out.Plan.Blockers, wire.FlowBlocker{StepID: step, Code: code,
		Reason: wire.LocalText{ZH: zh, EN: en}, Next: next})
}

// previewFlow checks everything that would make a run fail before it is asked
// for. It reads only: no write, cost or delete tool is called.
func (a *App) previewFlow(ctx context.Context, owner string, in wire.RunInput) (flowFrozen, error) {
	ctx = withPluginIndex(ctx)
	store := a.flowStore()
	f, err := store.flow(ctx, owner, in.FlowID)
	if err != nil {
		return flowFrozen{}, err
	}
	if in.Version == 0 {
		in.Version = f.Version
	}
	version, err := store.version(ctx, f.ID, in.Version)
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
	p := &flowPreview{a: a, ctx: ctx, owner: owner, now: time.Now(), def: def, index: index, inputs: in.Inputs, probed: map[string]bool{},
		out: flowFrozen{Product: def.Product, Kind: def.Kind, VersionLabel: label, DefinitionDigest: version.Digest, Minutes: def.Limits.Minutes,
			Plan: wire.FlowPlan{FlowID: f.ID, Version: in.Version, Inputs: in.Inputs, Asks: []wire.FlowAsk{}, Steps: []wire.FlowPlanStep{},
				Keeps: []wire.LocalText{}, Blockers: []wire.FlowBlocker{}}}}
	if p.states, err = a.flowDependencies(ctx, owner, def); err != nil {
		return flowFrozen{}, err
	}
	active, err := store.activeRun(ctx, owner, f.ProductID, f.Kind)
	if err != nil {
		return flowFrozen{}, err
	}
	if active != nil {
		p.block("", wire.FlowErrRunActive, strings.TrimSpace(active.VersionLabel+" 正在进行"), strings.TrimSpace(active.VersionLabel+" is in progress"),
			flowNext("open_run", "runId", active.RunID))
	}
	for _, check := range def.Preflight {
		p.preflight(check)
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
		older, err := store.version(ctx, f.ID, succeeded)
		if err != nil {
			return flowFrozen{}, err
		}
		diff := diffFlowVersions(older, version)
		p.out.Plan.Diff = &diff
	}
	p.out.Plan.PlanDigest, err = p.out.digest()
	return p.out, err
}

// digest covers what the user agrees to. Prices enter it through the limits and
// the lines shown; the time of the quote does not.
func (f flowFrozen) digest() (string, error) {
	f.Plan.PlanDigest, f.Plan.Diff, f.Plan.ReleasedBefore, f.Plan.GrantMatched = "", nil, false, false
	f.Plan.Asks = slices.Clone(f.Plan.Asks)
	for i, ask := range f.Plan.Asks {
		if ask.Preview != nil {
			shown := *ask.Preview
			shown.Quote, shown.PreviewHash = nil, ""
			f.Plan.Asks[i].Preview = &shown
		}
	}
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
		p.block(step, "site_unsupported", "这里不能直接执行这一步", "This step can’t run here", flowNext("enter_address"))
		return out, false, nil
	}
	if state.State != "ready" {
		zh, en, next := name.ZH+"现在不能用", name.EN+" isn’t available right now", "open_plugin"
		switch state.State {
		case "missing", "not_in_catalog", "untrusted":
			zh, en, next = "还没有安装"+name.ZH, name.EN+" isn’t installed", "install_plugin"
		case "not_connected":
			zh, en, next = name.ZH+"还没有连接账号", name.EN+" isn’t connected", "connect"
		case "outdated":
			zh, en, next = name.ZH+"需要更新", name.EN+" needs an update", "update_plugin"
		case "machine_offline":
			zh, en, next = state.MachineName+"不在线", state.MachineName+" is offline", "bring_online"
		}
		p.block(step, wire.FlowReasonDependencyBlocked, zh, en, flowNext(next, "plugin", ref.Plugin, "installId", state.InstallID))
		return out, false, nil
	}
	rows, err := p.a.callableTools(p.ctx, p.index, at)
	if err != nil {
		return out, false, err
	}
	row, ok := rows[ref.Name]
	if !ok {
		p.block(step, wire.FlowReasonDependencyBlocked, name.ZH+"现在不能用", name.EN+" isn’t available right now",
			flowNext("open_plugin", "plugin", ref.Plugin, "installId", at.install.ID))
		return out, false, nil
	}
	out = flowTarget{at: at, tool: p.a.opsCurrentToolRisk(at.service, row)}
	// A run is judged as an unattended agent, so a switched off ability is off.
	if opsGate(at.service, out.tool, "flow", false, true) == opsDeny {
		p.block(step, wire.FlowReasonPolicyDenied, "你关闭了这项权限", "You turned this permission off",
			flowNext("change_permission", "serviceId", at.service.ID))
		return out, false, nil
	}
	return out, true, nil
}

// flowArgs fills in the inputs. Without a release time the marker stays, and so
// does every $from: ready reports that nothing is left to fill in.
func flowArgs(raw json.RawMessage, inputs map[string]string, releaseAt string) (out json.RawMessage, ready bool) {
	var parsed any = map[string]any{}
	if len(raw) > 0 && json.Unmarshal(raw, &parsed) != nil {
		return raw, false
	}
	ready = true
	var fill func(any) any
	fill = func(value any) any {
		switch value := value.(type) {
		case []any:
			list := make([]any, len(value))
			for i := range value {
				list[i] = fill(value[i])
			}
			return list
		case map[string]any:
			if id, ok := value["$input"].(string); ok {
				return inputs[id]
			}
			if parts, ok := value["$join"].([]any); ok {
				var joined strings.Builder
				for _, part := range parts {
					if text, ok := fill(part).(string); ok {
						joined.WriteString(text)
					} else {
						literal, _ := json.Marshal(part)
						joined.Write(literal)
					}
				}
				return joined.String()
			}
			if _, ok := value["$releaseAt"]; ok && releaseAt != "" {
				return releaseAt
			}
			if _, ok := value["$releaseAt"]; ok || value["$from"] != nil {
				ready = false
				return value
			}
			object := map[string]any{}
			for key, item := range value {
				object[key] = fill(item)
			}
			return object
		}
		return value
	}
	out, err := json.Marshal(fill(parsed))
	return out, ready && err == nil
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
	zh, en, next := "这一步现在做不了", "This step can’t be done right now", flowNext("open_plugin", "installId", target.at.install.ID)
	switch code {
	case "mcp_binding_required", "mcp_binding_expired", "mcp_credential_gone", "mcp_access_revoked":
		zh, en, next = "需要重新连接账号", "Connect the account again", connect
	case "ops_permission_denied", "credential_rejected":
		zh, en, next = "这个账号缺少权限", "This account is missing a permission", connect
	case "server_sold_out":
		code, zh, en, next = "sold_out", "这个地区暂时没有可用的服务器", "No servers available in this region right now", flowNext("change_spec")
	case "server_insufficient_balance", "server_quota_exceeded":
		zh, en, next = "账号余额或配额不够", "The account’s balance or quota is too low", connect
	case "server_billing_unknown":
		code, zh, en, next = wire.FlowReasonPriceUnknown, "查不到价格", "Price not available", flowNext("change_spec")
	case "mcp_input_invalid":
		zh, en, next = "有一项设置不可用", "A setting can’t be used", flowNext("edit_flow", "field", field)
	case "not_found":
		code, zh, en, next = "resource_missing", "要用到的对象不存在", "Something this step needs doesn’t exist", flowNext("edit_flow")
	default:
		code = wire.FlowReasonDependencyBlocked
	}
	if field != "" {
		zh, en = zh+"："+field, en+": "+field
	}
	p.block(step.ID, code, step.Label.ZH+"："+zh, step.Label.EN+": "+en, next)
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
	}
	switch {
	case check != nil:
		if check.Tool != nil {
			_, _, err := p.target(step.ID, *check.Tool)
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
	frozen.Args, _ = flowArgs(tool.Args, p.inputs, "")
	definition, _ := p.a.flowTools(p.index)(tool.Plugin, tool.Name)
	frozen.Risk = definition.Risk
	target, ok, err := p.target(step.ID, tool)
	if err != nil || !ok {
		return err
	}
	install, service := target.at.install, target.at.service
	frozen.InstallID, frozen.InstallDigest = install.ID, install.Version+":"+install.ManifestSHA256
	frozen.ServiceID, frozen.Risk = service.ID, opsRisk(target.tool)
	if service.AuthKind != "none" {
		binding, err := p.a.mcpReadBinding(p.ctx, service.ID, p.owner)
		if err != nil {
			return err
		}
		frozen.BindingEpoch = opsDigest([]byte(binding.ItemID), []byte(binding.CredentialRef), []byte(binding.MethodID))
	}
	if frozen.Risk == "read" {
		return nil
	}
	ask := wire.FlowAsk{StepID: step.ID, Label: step.Label, Risk: frozen.Risk, ServiceName: p.a.withServiceLabel(p.ctx, service).DisplayName}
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
			ask.Cap = p.price(step, shown)
		}
	case "delete":
		if tool.Deletes != nil && (len(shown.Deletes) > tool.Deletes.Max || slices.ContainsFunc(shown.Deletes, func(item wire.OpsPreviewItem) bool {
			return !slices.Contains(tool.Deletes.Kinds, item.Kind)
		})) {
			p.block(step.ID, "delete_exceeds", step.Label.ZH+"：要删除的比流程写的多", step.Label.EN+": would delete more than the flow allows", flowNext("edit_flow"))
		}
	}
	p.out.Plan.Asks = append(p.out.Plan.Asks, ask)
	return nil
}

// price is the most a cost step can spend: the highest hourly price and the
// disk for its whole time plus ten minutes, and traffic at full bandwidth with
// a tenth to spare. Anything not quoted is unknown, never zero.
func (p *flowPreview) price(step wire.FlowStep, shown opsStoredPreview) *wire.Money {
	tool, quote, currency := *step.Tool, shown.Quote, p.def.Limits.Cost.Currency
	unknown := func() *wire.Money {
		p.block(step.ID, wire.FlowReasonPriceUnknown, step.Label.ZH+"：查不到价格", step.Label.EN+": price not available", flowNext("change_spec"))
		return nil
	}
	var compute, disk, traffic int64
	if tool.MaxMinutes == 0 {
		if quote == nil || quote.Per != "" && quote.Per != "once" || quote.Unit.Currency != currency || quote.Unit.AmountMinor <= 0 {
			return unknown()
		}
		compute = quote.Unit.AmountMinor
	} else {
		if quote == nil || quote.MaxPerHour == nil || quote.MaxPerHour.Currency != currency || quote.MaxPerHour.AmountMinor <= 0 ||
			quote.Traffic == nil || shown.ServerQuote == nil || shown.ServerQuote.Prices.Currency != currency {
			return unknown()
		}
		diskPerHour, ok := new(big.Rat).SetString(shown.ServerQuote.Prices.DiskPerHour.String())
		bandwidth, perGB := quote.Traffic.BandwidthMbps, quote.Traffic.UnitPerGB
		if !ok || diskPerHour.Sign() <= 0 || bandwidth < 0 || bandwidth > 0 && (perGB.Currency != currency || perGB.AmountMinor <= 0) {
			return unknown()
		}
		minutes := int64(tool.MaxMinutes + 10)
		hours := big.NewRat(minutes, 60)
		compute = flowRoundUp(new(big.Rat).Mul(big.NewRat(quote.MaxPerHour.AmountMinor, 1), hours))
		disk = flowRoundUp(new(big.Rat).Mul(diskPerHour.Mul(diskPerHour, big.NewRat(100, 1)), hours))
		// Mbps × seconds ÷ 8 is megabytes, ÷ 1000 gigabytes, × 1.1.
		traffic = flowRoundUp(new(big.Rat).Mul(big.NewRat(int64(bandwidth)*minutes*60*11, 8*1000*10), big.NewRat(perGB.AmountMinor, 1)))
		if bandwidth > 0 {
			p.out.Plan.Cap.TrafficBasis = wire.LocalText{ZH: "按带宽全程用满计算", EN: "Assumes the bandwidth is fully used the whole time"}
		}
		p.out.Plan.Cap.MaxMinutes = max(p.out.Plan.Cap.MaxMinutes, tool.MaxMinutes)
		p.clock(step, quote.VendorTime)
	}
	total := &wire.Money{AmountMinor: compute + disk + traffic, Currency: currency}
	p.compute, p.disk, p.traffic = p.compute+compute, p.disk+disk, p.traffic+traffic
	if tool.Cap == nil || total.AmountMinor > tool.Cap.AmountMinor {
		p.overBudget(step.ID, step.Label.ZH+"：", step.Label.EN+": ")
	}
	return total
}

func flowRoundUp(value *big.Rat) int64 {
	quotient, rest := new(big.Int).QuoRem(value.Num(), value.Denom(), new(big.Int))
	if rest.Sign() > 0 {
		quotient.Add(quotient, big.NewInt(1))
	}
	return quotient.Int64()
}

func (p *flowPreview) overBudget(step, zh, en string) {
	p.block(step, wire.FlowReasonOverBudget, zh+"价格超过了流程写的上限", en+"the price is above the flow’s limit", flowNext("change_spec"))
}

// clock: a release time is computed here and kept by the vendor.
func (p *flowPreview) clock(step wire.FlowStep, vendorTime string) {
	at, err := time.Parse(time.RFC3339, vendorTime)
	if err == nil && at.Sub(p.now).Abs() > 2*time.Minute {
		p.block(step.ID, "clock_skew", "云鸢服务器的时间不准，请联系管理员校准", "The Kite server’s clock is off. Ask your administrator to correct it",
			flowNext("contact_admin"))
	}
}

func (p *flowPreview) budget() {
	currency := p.def.Limits.Cost.Currency
	money := func(amount int64) wire.Money { return wire.Money{AmountMinor: amount, Currency: currency} }
	total := p.compute + p.disk + p.traffic
	limits := &p.out.Plan.Cap
	limits.Total, limits.Compute, limits.Disk, limits.Traffic = money(total), money(p.compute), money(p.disk), money(p.traffic)
	if total > p.def.Limits.Cost.AmountMinor {
		p.overBudget("", "合计", "In total ")
	}
}

func (a *App) postFlowPreview(c *gin.Context) {
	owner, ok := a.mcpWebActor(c, true)
	var in wire.RunInput
	if !ok || !decodeFlowBody(c, &in) {
		return
	}
	in.FlowID = c.Param("id")
	if in.Inputs == nil {
		in.Inputs = map[string]string{}
	}
	frozen, err := a.previewFlow(c.Request.Context(), owner, in)
	if err != nil {
		writeFlowError(c, err)
		return
	}
	c.JSON(http.StatusOK, frozen.Plan)
}
