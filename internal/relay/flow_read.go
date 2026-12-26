package relay

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/internal/relay/flows"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// Reading runs. HTTP and the agent tools use the same functions, which take who
// is asking: the user and their agents see all the user's runs, an application
// its own and, with flow_runs allowed, the others read-only. A run the caller
// may not see does not exist for them.

const (
	flowRunPageSize, flowRunPageMax     = 20, 50
	flowEventPageSize, flowEventPageMax = 100, 200
)

// flowRunScope is what a caller may see. app is the calling application's own
// name; all is set when runs of every application are open to the caller.
type flowRunScope struct {
	kind flows.CallerKind
	app  string
	all  bool
}

func (s flowRunScope) own(app string) bool  { return s.kind != flows.CallerApp || app == s.app }
func (s flowRunScope) sees(app string) bool { return s.all || s.own(app) }

func (a *App) flowReadScope(ctx context.Context, who flows.Caller) (flowRunScope, error) {
	scope := flowRunScope{kind: who.Kind, all: who.Kind != flows.CallerApp}
	if scope.all {
		return scope, nil
	}
	install, _, _, err := a.appInstallFor(ctx, who.Owner, who.InstallID)
	if err != nil {
		return scope, err
	}
	scope.app = install.Name
	scope.all, err = a.appPermissionAllowed(ctx, who.Owner, who.InstallID, "flow_runs")
	return scope, err
}

// flowRequester is who a new run is recorded as asked by.
func flowRequester(who flows.Caller) wire.OpsActor {
	by := who.Actor
	if by.Kind != "" {
		return by
	}
	switch who.Kind {
	case flows.CallerAgent:
		return wire.OpsActor{Kind: "agent", SessionID: who.SessionID}
	case flows.CallerApp:
		return wire.OpsActor{Kind: "app"}
	}
	return wire.OpsActor{Kind: "me"}
}

// flowSnapshot is one run with what the reader needs to present it.
type flowSnapshot struct {
	run    flowRun
	frozen flowFrozen
	steps  []flowRunStep
}

func (a *App) flowLoad(ctx context.Context, owner string, scope flowRunScope, runID string) (flowSnapshot, error) {
	var out flowSnapshot
	var err error
	out.run, out.steps, err = a.flowStore().get(ctx, owner, runID)
	// An empty owner reads any account's run, which no reader may.
	if errors.Is(err, errFlowMissing) || err == nil && owner == "" {
		return out, flowRefusal(wire.FlowErrNotFound)
	}
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal([]byte(out.run.Plan), &out.frozen); err != nil {
		return out, err
	}
	if !scope.sees(out.frozen.App) {
		return out, flowRefusal(wire.FlowErrNotFound)
	}
	return out, nil
}

// flowReadRun is one run as the caller sees it, with what was confirmed only
// when asked for.
func (a *App) flowReadRun(ctx context.Context, who flows.Caller, runID string, withPlan bool) (wire.FlowRun, error) {
	var none wire.FlowRun
	ctx = withPluginIndex(ctx)
	scope, err := a.flowReadScope(ctx, who)
	if err != nil {
		return none, err
	}
	r, err := a.flowLoad(ctx, who.Owner, scope, runID)
	if err != nil {
		return none, err
	}
	next, err := a.flowStore().lastSeq(ctx, runID)
	if err != nil {
		return none, err
	}
	view, err := flowView(r.run, r.steps, next)
	if err != nil {
		return none, err
	}
	if !withPlan {
		view.Plan = nil
	}
	if view.SpentEstimate.AmountMinor, err = a.flowSpent(ctx, r); err != nil {
		return none, err
	}
	view.Actions = []string{}
	if scope.own(r.frozen.App) {
		view.Actions = flowActionsFor(scope.kind, r.frozen, r.run, r.steps)
		view.NeedsUser = flowNeedsUser(view.Actions, r)
	}
	current, _, standing := flowStandsAt(r)
	def := r.frozen.Definition
	all := slices.Concat(def.Steps, def.Undo, def.Always)
	for i := range view.Steps {
		step := &view.Steps[i]
		// Why a run stopped before its step did is kept on the run only.
		if standing && step.Code == "" && step.StepID == current.ID {
			step.Code = r.run.Code
		}
		// Step ids are unique across the three lists.
		if at := slices.IndexFunc(all, func(s wire.FlowStep) bool { return s.ID == step.StepID }); at >= 0 {
			step.Reason, step.Next = a.flowWords(ctx, r, all[at], step.Code)
		}
	}
	a.flowStanding(ctx, scope, r, &view.FlowRunSummary)
	return view, nil
}

// flowNeedsUser reports whether the user has a way past where the run stands that
// a reader offered these actions does not: judging a result, trying again, or
// vouching for what was left behind.
func flowNeedsUser(offered []string, r flowSnapshot) bool {
	return slices.ContainsFunc(flowActionsFor(flows.CallerWeb, r.frozen, r.run, r.steps), func(action string) bool {
		return (action == wire.FlowActionRetry || slices.Contains(flowUsersOwn, action)) && !slices.Contains(offered, action)
	})
}

// flowStandsAt is the step a run that has not ended stands at: the one in
// progress, else the one that went wrong or was left undone, which a failed
// cleanup finds among the cleanup steps.
func flowStandsAt(r flowSnapshot) (wire.FlowStep, flowRunStep, bool) {
	all := r.frozen.Definition.Steps
	if flowRunEnded(r.run.State) || len(all) == 0 {
		return wire.FlowStep{}, flowRunStep{}, false
	}
	step, row, ok := flowCurrentStep(r.frozen.Definition, r.steps)
	if ok && r.run.State != wire.FlowRunCleanupFailed {
		return step, row, true
	}
	t := &flowTx{run: r.run, frozen: r.frozen, steps: r.steps}
	if step, row, ok = flowNoticeAt(t); ok {
		return step, row, true
	}
	// Every step is through and the run is cleaning up.
	step = all[len(all)-1]
	if last := t.row(wire.FlowGroupSteps, step.ID); last != nil {
		row = *last
	}
	return step, row, true
}

// flowStanding fills in what a summary says about a run that has not ended.
func (a *App) flowStanding(ctx context.Context, scope flowRunScope, r flowSnapshot, out *wire.FlowRunSummary) {
	step, row, ok := flowStandsAt(r)
	if !ok {
		return
	}
	// Only the main steps are counted: a cleanup step has index 0.
	all := r.frozen.Definition.Steps
	current := &wire.FlowRunCurrent{StepID: step.ID, Label: step.Label, Kind: step.Kind, State: row.State, Code: row.Code,
		Index: slices.IndexFunc(all, func(s wire.FlowStep) bool { return s.ID == step.ID }) + 1, Total: len(all),
		Actions: []string{}, ReleaseAt: flowTime(r.run.ReleaseAt), Address: flowOpenAddress(r.frozen, r.steps)}
	if current.Code == "" {
		current.Code = r.run.Code
	}
	current.Reason, current.Next = a.flowWords(ctx, r, step, current.Code)
	if scope.own(r.frozen.App) {
		current.Actions = flowActionsFor(scope.kind, r.frozen, r.run, r.steps)
		current.NeedsUser = flowNeedsUser(current.Actions, r)
	}
	out.Current = current
	out.Ready = r.run.Kind == wire.FlowKindEnvironment && step.Kind == wire.FlowStepHold && row.State == wire.FlowStepRunning &&
		(r.run.State == wire.FlowRunRunning || r.run.State == wire.FlowRunPaused)
}

// flowSubjects is what a reason sentence may name.
type flowSubjects struct {
	name, vendor  wire.LocalText // the step's service and the one the run pays
	machine, time string
}

// flowSubjectsAt gathers what the sentences about one step name. Services go by
// their plugin's display name; named says what that is.
func (a *App) flowSubjectsAt(frozen flowFrozen, releaseAt int64, zone *time.Location, step wire.FlowStep,
	named func(plugin string) wire.LocalText) flowSubjects {
	name := func(tool *wire.FlowTool) wire.LocalText {
		if tool == nil || tool.Plugin == "" {
			return wire.LocalText{}
		}
		return named(tool.Plugin)
	}
	out := flowSubjects{name: name(flowStepTool(step)), time: time.UnixMilli(releaseAt).In(zone).Format("15:04")}
	// The vendor is the service the run pays.
	for _, paid := range frozen.Definition.Steps {
		if flowStepCap(paid) != 0 {
			out.vendor = name(paid.Tool)
			break
		}
	}
	if step.Entry != nil {
		out.machine = a.machineDisplayName(step.Entry.Machine)
	}
	return out
}

// flowReason says in one language why a step stopped, or what to do about it.
// A sentence never loses its subject: a service nobody named is still "the service".
func flowReason(locale agenttext.Locale, key string, s flowSubjects) string {
	name, vendor := s.name.ZH, s.vendor.ZH
	if locale == agenttext.EN {
		name, vendor = s.name.EN, s.vendor.EN
	}
	named := agenttext.P{"name": name, "vendor": cmp.Or(vendor, name), "machine": s.machine, "time": s.time}
	for field, word := range map[string]string{"name": "flow.word.service", "vendor": "flow.word.vendor", "machine": "flow.word.machine"} {
		if named[field] == "" {
			named[field] = agenttext.T(locale, word, nil)
		}
	}
	text := agenttext.T(locale, key, named)
	first, size := utf8.DecodeRuneInString(text)
	return string(unicode.ToUpper(first)) + text[size:]
}

func flowReasonKey(step wire.FlowStep, code string) string {
	if code == wire.FlowReasonResultUnknown && step.Tool != nil && step.Tool.Cap != nil {
		return "flow.reason.result_unknown.cost"
	}
	return "flow.reason." + code
}

// flowWords says in the user's words why a step stopped and, where there is
// something to do besides the run's actions, what. A pause someone asked for
// needs neither.
func (a *App) flowWords(ctx context.Context, r flowSnapshot, step wire.FlowStep, code string) (reason, next *wire.LocalText) {
	switch code {
	case "", wire.FlowReasonByUser, wire.FlowReasonByAgent:
		return nil, nil
	}
	installed, err := a.pluginIndexFor(ctx, r.run.Owner)
	if err != nil {
		installed = nil // the directory may still know the name
	}
	zone, err := a.accountTimezone(ctx, r.run.Owner)
	if err != nil {
		zone = time.UTC
	}
	subjects := a.flowSubjectsAt(r.frozen, r.run.ReleaseAt, zone, step, func(plugin string) wire.LocalText {
		if name, found := a.findPluginName(ctx, installed, plugin); found {
			return name
		}
		return wire.LocalText{}
	})
	text := func(key string) *wire.LocalText {
		return &wire.LocalText{ZH: flowReason(agenttext.ZH, key, subjects), EN: flowReason(agenttext.EN, key, subjects)}
	}
	reason = text(flowReasonKey(step, code))
	switch code {
	case wire.FlowReasonPolicyDenied:
		next = text("flow.next.policy_denied")
	case wire.FlowReasonResourceLost:
		next = text("flow.next.resource_lost")
	}
	return reason, next
}

// flowRunQuery selects runs; a zero field selects everything.
type flowRunQuery struct {
	productID, kind, app string
	active               *bool
	// The last run of the page before.
	beforeAt int64
	beforeID string
	limit    int
}

// flowListRuns is a page of runs, newest first, without their steps or what was
// confirmed.
func (a *App) flowListRuns(ctx context.Context, who flows.Caller, q flowRunQuery, after string) (wire.FlowRunPage, error) {
	page := wire.FlowRunPage{Runs: []wire.FlowRunSummary{}}
	ctx = withPluginIndex(ctx)
	scope, err := a.flowReadScope(ctx, who)
	if err != nil || who.Owner == "" {
		return page, err
	}
	if !scope.all {
		if q.app != "" && q.app != scope.app {
			return page, nil
		}
		q.app = scope.app
	}
	if after != "" {
		at, id, _ := strings.Cut(after, ":")
		if q.beforeAt, err = strconv.ParseInt(at, 10, 64); err != nil || id == "" {
			return page, flowRefusal(wire.FlowErrInvalid)
		}
		q.beforeID = id
	}
	if q.limit <= 0 {
		q.limit = flowRunPageSize
	}
	size := min(q.limit, flowRunPageMax)
	q.limit = size + 1
	runs, err := a.flowStore().list(ctx, who.Owner, q)
	if err != nil {
		return page, err
	}
	if len(runs) > size {
		runs = runs[:size]
		page.Next = strconv.FormatInt(runs[size-1].CreatedAt, 10) + ":" + runs[size-1].ID
	}
	for _, run := range runs {
		r := flowSnapshot{run: run}
		if err := json.Unmarshal([]byte(run.Plan), &r.frozen); err != nil {
			return page, err
		}
		if !flowRunEnded(run.State) {
			if r.run, r.steps, err = a.flowStore().get(ctx, who.Owner, run.ID); errors.Is(err, errFlowMissing) {
				continue
			} else if err != nil {
				return page, err
			}
		}
		summary := flowSummary(r.frozen, r.run)
		a.flowStanding(ctx, scope, r, &summary)
		page.Runs = append(page.Runs, summary)
	}
	return page, nil
}

// flowEventQuery selects a stretch of a log: the lines after one, else the last
// ones before one, else the last ones.
type flowEventQuery struct {
	stepID        string
	after, before *int64
	limit         int
}

func (a *App) flowReadEvents(ctx context.Context, who flows.Caller, runID string, q flowEventQuery) (wire.FlowEventPage, error) {
	page := wire.FlowEventPage{Events: []wire.FlowEvent{}}
	scope, err := a.flowReadScope(ctx, who)
	if err != nil {
		return page, err
	}
	if _, err := a.flowLoad(ctx, who.Owner, scope, runID); err != nil {
		return page, err
	}
	if q.limit <= 0 {
		q.limit = flowEventPageSize
	}
	q.limit = min(q.limit, flowEventPageMax)
	// Read before the lines, so that reading on from it skips nothing.
	newest, err := a.flowStore().lastSeq(ctx, runID)
	if err != nil {
		return page, err
	}
	events, more, err := a.flowStore().events(ctx, runID, q)
	if err != nil {
		return page, err
	}
	page.More = more
	page.Events = append(page.Events, events...)
	switch {
	case q.after == nil:
		page.Next = newest
		if n := len(events); n != 0 {
			page.Next = max(newest, events[n-1].Seq)
		}
	case len(events) != 0:
		page.Next = events[len(events)-1].Seq
	default:
		page.Next = *q.after
	}
	return page, nil
}

func (a *App) getFlowRuns(c *gin.Context) {
	owner, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	q := flowRunQuery{productID: c.Query("productId"), kind: c.Query("kind"), app: c.Query("app")}
	q.limit, _ = strconv.Atoi(c.Query("limit"))
	if active, err := strconv.ParseBool(c.Query("active")); err == nil {
		q.active = &active
	}
	writeFlowRead(c)(a.flowListRuns(c.Request.Context(), flowWebCaller(owner), q, c.Query("after")))
}

func (a *App) getFlowRun(c *gin.Context) {
	owner, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	plan, _ := strconv.ParseBool(c.Query("plan"))
	writeFlowRead(c)(a.flowReadRun(c.Request.Context(), flowWebCaller(owner), c.Param("id"), plan))
}

func (a *App) getFlowRunEvents(c *gin.Context) {
	owner, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	q := flowEventQuery{stepID: c.Query("stepId")}
	q.limit, _ = strconv.Atoi(c.Query("limit"))
	for name, target := range map[string]**int64{"after": &q.after, "before": &q.before} {
		if text := c.Query(name); text != "" {
			seq, err := strconv.ParseInt(text, 10, 64)
			if err != nil {
				writeFlowError(c, flowRefusal(wire.FlowErrInvalid))
				return
			}
			*target = &seq
		}
	}
	writeFlowRead(c)(a.flowReadEvents(c.Request.Context(), flowWebCaller(owner), c.Param("id"), q))
}

func writeFlowRead(c *gin.Context) func(any, error) {
	return func(body any, err error) {
		if err != nil {
			writeFlowError(c, err)
			return
		}
		c.JSON(http.StatusOK, body)
	}
}
