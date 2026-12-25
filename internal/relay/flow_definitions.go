package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pmezard/go-difflib/difflib"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

const (
	flowPageSize = 20
	flowBodyMax  = 2 << 20
)

// flowTools resolves a plugin name against what the member has installed. Only
// built-in and directory plugins count.
func (a *App) flowTools(index *pluginIndex) flowToolLookup {
	return func(plugin, name string) (addon.Tool, bool) {
		at, ok := index.choose(plugin, 0)
		if !ok || !trustedPlugin(at.install.Source) {
			return addon.Tool{}, false
		}
		definition, ok := at.manifest.Tools[name]
		return definition, ok
	}
}

// saveFlow stores a new version of a flow. author is who wrote it: the engine
// contract carries the owner only.
func (a *App) saveFlow(ctx context.Context, owner string, author wire.OpsActor, in wire.SaveFlow) (wire.FlowVersion, error) {
	index, err := a.pluginIndexFor(ctx, owner)
	if err != nil {
		return wire.FlowVersion{}, err
	}
	problems := validateFlow(in.Definition, in.Scripts, a.flowTools(index))
	bad := func(field string, ok bool) {
		if !ok {
			problems = append(problems, wire.FlowProblem{Field: field, Code: "invalid"})
		}
	}
	bad("app", flowIDPattern.MatchString(in.App))
	bad("name", flowText(in.Name, 120))
	bad("note", len(in.Note) <= 1000)
	for field, text := range map[string]string{"name": in.Name, "note": in.Note} {
		if redact.HasSecret([]byte(text)) {
			problems = append(problems, wire.FlowProblem{Field: field, Code: "secret"})
		}
	}
	now := time.Now()
	def := in.Definition
	f := flowRow{ID: "fl_" + newOpsID(now)[3:], Owner: owner, App: in.App, ProductID: def.Product.ID, ProductName: def.Product.Name,
		Kind: def.Kind, Name: strings.TrimSpace(in.Name), CreatedMS: now.UnixMilli(), UpdatedMS: now.UnixMilli()}
	store := a.flowDefs()
	if in.FlowID == "" {
		bad("baseVersion", in.BaseVersion == 0)
	} else {
		current, err := store.flow(ctx, owner, in.FlowID)
		if err != nil {
			return wire.FlowVersion{}, err
		}
		if current.Version != in.BaseVersion {
			return wire.FlowVersion{}, flowConflict(current.Version)
		}
		// A flow stays with its app, product and purpose.
		bad("app", current.App == f.App)
		bad("product.id", current.ProductID == f.ProductID)
		bad("kind", current.Kind == f.Kind)
		f.ID = current.ID
	}
	if len(problems) > 0 {
		refused := flowRefusal(wire.FlowErrInvalid)
		refused.Problems = problems
		return wire.FlowVersion{}, refused
	}
	raw, err := json.Marshal(def)
	if err != nil {
		return wire.FlowVersion{}, err
	}
	v := flowVersionRow{Scripts: in.Scripts, FlowVersion: wire.FlowVersion{FlowID: f.ID, Version: in.BaseVersion + 1,
		Digest: opsDigest(raw), Note: in.Note, Author: author, CreatedAt: flowTime(f.UpdatedMS), Definition: def}}
	if err := store.save(ctx, f, in.BaseVersion, v); err != nil {
		return v.FlowVersion, err
	}
	a.auditFlow("flow.saved", owner, author.SessionID, f.ID, map[string]any{
		"flowId": f.ID, "flowVersion": v.Version, "app": f.App, "kind": f.Kind, "productId": f.ProductID, "by": author.Kind})
	return v.FlowVersion, nil
}

// diffFlowVersions lists the steps and scripts that differ from an older version.
func diffFlowVersions(older, newer flowVersionRow) wire.FlowDiff {
	out := wire.FlowDiff{Against: older.Version, Steps: []wire.FlowStepDiff{}, Scripts: []wire.FlowScriptDiff{}}
	type placed struct {
		step  wire.FlowStep
		lines []string
	}
	// A step's place is told by the step before it among those both versions
	// keep in the same group, so adding one does not move the rest.
	groups := func(def wire.FlowDefinition) map[string][]wire.FlowStep {
		return map[string][]wire.FlowStep{wire.FlowGroupSteps: def.Steps, wire.FlowGroupUndo: def.Undo, wire.FlowGroupAlways: def.Always}
	}
	places := func(def wire.FlowDefinition) map[string]string {
		out := map[string]string{}
		for group, list := range groups(def) {
			for _, step := range list {
				out[step.ID] = group
			}
		}
		return out
	}
	was, is := places(older.Definition), places(newer.Definition)
	index := func(def wire.FlowDefinition) (map[string]placed, []string) {
		steps, order := map[string]placed{}, []string{}
		for _, group := range []string{wire.FlowGroupSteps, wire.FlowGroupUndo, wire.FlowGroupAlways} {
			previous := ""
			for _, step := range groups(def)[group] {
				steps[step.ID] = placed{step, append([]string{"group: " + group, "after: " + previous}, flowLines(step)...)}
				order = append(order, step.ID)
				if was[step.ID] == is[step.ID] {
					previous = step.ID
				}
			}
		}
		return steps, order
	}
	before, beforeOrder := index(older.Definition)
	after, afterOrder := index(newer.Definition)
	for _, id := range afterOrder {
		next := after[id]
		previous, existed := before[id]
		change := wire.FlowStepDiff{StepID: id, Label: next.step.Label, Change: "added", Lines: flowLineDiff(previous.lines, next.lines)}
		if existed {
			change.Change = "changed"
		}
		if len(change.Lines) > 0 {
			out.Steps = append(out.Steps, change)
		}
	}
	for _, id := range beforeOrder {
		if _, kept := after[id]; !kept {
			out.Steps = append(out.Steps, wire.FlowStepDiff{StepID: id, Label: before[id].step.Label, Change: "removed",
				Lines: flowLineDiff(before[id].lines, nil)})
		}
	}
	// Everything outside the steps: limits, inputs and the checks before a run.
	outside := func(def wire.FlowDefinition) []string {
		def.Steps, def.Undo, def.Always = nil, nil, nil
		return flowLines(def)
	}
	if lines := flowLineDiff(outside(older.Definition), outside(newer.Definition)); len(lines) > 0 {
		out.Steps = append(out.Steps, wire.FlowStepDiff{Label: flowSentence("flow.blocker.settings_changed", wire.LocalText{}), Change: "changed", Lines: lines})
	}
	names := []string{}
	for name := range newer.Scripts {
		names = append(names, name)
	}
	for name := range older.Scripts {
		if _, kept := newer.Scripts[name]; !kept {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		if older.Scripts[name] == newer.Scripts[name] {
			continue
		}
		// Writing to a string cannot fail.
		patch, _ := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{A: difflib.SplitLines(older.Scripts[name]),
			B: difflib.SplitLines(newer.Scripts[name]), FromFile: name, ToFile: name, Context: 3})
		// A script may hold a key; what is shown of it does not.
		out.Scripts = append(out.Scripts, wire.FlowScriptDiff{Path: name, Patch: redact.String(patch)})
	}
	return out
}

// flowLines writes a value as one "path: value" line per leaf, in a fixed order.
func flowLines(value any) []string {
	raw, err := json.Marshal(value)
	var parsed any
	if err != nil || json.Unmarshal(raw, &parsed) != nil {
		return nil
	}
	var out []string
	var walk func(prefix string, value any)
	walk = func(prefix string, value any) {
		switch value := value.(type) {
		case map[string]any:
			keys := mapsKeys(value)
			slices.Sort(keys)
			for _, key := range keys {
				walk(strings.TrimPrefix(prefix+"."+key, "."), value[key])
			}
		case []any:
			for i, item := range value {
				walk(prefix+"."+strconv.Itoa(i), item)
			}
		case nil:
		default:
			leaf, _ := json.Marshal(value)
			out = append(out, prefix+": "+string(leaf))
		}
	}
	walk("", parsed)
	return out
}

func flowLineDiff(before, after []string) []string {
	out := []string{}
	for _, line := range before {
		if !slices.Contains(after, line) {
			out = append(out, "- "+line)
		}
	}
	for _, line := range after {
		if !slices.Contains(before, line) {
			out = append(out, "+ "+line)
		}
	}
	return out
}

func (a *App) getFlows(c *gin.Context) {
	owner, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(c.Query("limit"))
	page, err := a.flowPage(c.Request.Context(), owner, c.Query("app"), c.Query("after"), limit)
	if err != nil {
		writeFlowError(c, err)
		return
	}
	c.JSON(http.StatusOK, page)
}

// flowPage is a page of flows with their last runs.
func (a *App) flowPage(ctx context.Context, owner, app, after string, limit int) (wire.FlowPage, error) {
	if limit < 1 || limit > 100 {
		limit = flowPageSize
	}
	store := a.flowDefs()
	rows, next, err := store.list(ctx, owner, app, after, limit)
	ids := make([]any, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	var last map[string]*wire.FlowRunSummary
	if err == nil {
		last, err = store.lastRuns(ctx, owner, ids)
	}
	if err != nil {
		return wire.FlowPage{}, err
	}
	page := wire.FlowPage{Flows: make([]wire.Flow, 0, len(rows)), Next: next}
	for _, row := range rows {
		view := row.view()
		view.LastRun = last[row.ID]
		page.Flows = append(page.Flows, view)
	}
	return page, nil
}

// getFlow returns one version (the current one by default) and, with against,
// what changed since that older version.
func (a *App) getFlow(c *gin.Context) {
	owner, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	version, err := strconv.Atoi(c.Query("version"))
	if err != nil {
		version = 0
	}
	against, err := strconv.Atoi(c.Query("against"))
	if err != nil {
		against = -1
	}
	detail, err := a.flowDetail(c.Request.Context(), owner, c.Param("id"), version, against)
	if err != nil {
		writeFlowError(c, err)
		return
	}
	c.JSON(http.StatusOK, detail)
}

// flowDetail is one version of a flow, the current one for 0, and what changed
// since against unless that is negative.
func (a *App) flowDetail(ctx context.Context, owner, id string, version, against int) (wire.FlowDetail, error) {
	var out wire.FlowDetail
	store := a.flowDefs()
	f, err := store.flow(ctx, owner, id)
	if err != nil {
		return out, err
	}
	if version == 0 {
		version = f.Version
	}
	// Scripts are read only to be compared.
	current, err := store.version(ctx, f.ID, version, against >= 0)
	if err != nil {
		return out, err
	}
	last, err := store.lastRuns(ctx, owner, []any{f.ID})
	if err != nil {
		return out, err
	}
	out = wire.FlowDetail{Flow: f.view(), Current: current.FlowVersion}
	out.Flow.LastRun = last[f.ID]
	if against >= 0 {
		older, err := store.version(ctx, f.ID, against, true)
		if err != nil {
			return out, err
		}
		diff := diffFlowVersions(older, current)
		out.Diff = &diff
	}
	return out, nil
}

// decodeFlowBody refuses unknown fields: a misspelt one would be dropped.
func decodeFlowBody(c *gin.Context, into any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, flowBodyMax))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		refused := flowRefusal(wire.FlowErrInvalid)
		refused.Problems = []wire.FlowProblem{{Field: "body", Code: "invalid"}}
		writeFlowError(c, refused)
		return false
	}
	return true
}

func (a *App) postFlow(c *gin.Context) {
	owner, ok := a.mcpWebActor(c, true)
	var in wire.SaveFlow
	if !ok || !decodeFlowBody(c, &in) {
		return
	}
	version, err := a.saveFlow(c.Request.Context(), owner, wire.OpsActor{Kind: "me"}, in)
	if err != nil {
		writeFlowError(c, err)
		return
	}
	c.JSON(http.StatusOK, version)
}
