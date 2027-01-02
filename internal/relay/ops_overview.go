package relay

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/wire"
)

const (
	// opsProbeCallSeconds caps each of the probe, billing and resources calls.
	// Not shorter: the cloud plugins give up by themselves at 28 seconds, and a
	// relay that stops first makes a computer's host end the plugin and count a
	// crash (kit/addonhost).
	opsProbeCallSeconds = 30
	// opsProbeTimeout covers one capped call, addonBudgetMargin, and 6 seconds
	// to read the credential and send the calls.
	opsProbeTimeout = 38 * time.Second
)

type opsOverviewCache struct {
	mu   sync.Mutex
	rows map[opsOverviewKey]opsCachedConnection
}

type opsOverviewKey struct {
	member, service string
	serviceRev      int64
	bindingRev      int64
}

type opsCachedConnection struct {
	until      time.Time
	connection wire.OpsConnection
}

// opsPick narrows an overview so no service waits on another: names lists the
// connections without asking any service, only asks a single one.
type opsPick struct {
	only  string
	names bool
}

func (a *App) opsOverview(ctx context.Context, member, scope string, refresh bool, who *mcpCaller, pick opsPick) (wire.OpsOverview, error) {
	view := wire.OpsOverview{Connections: make([]wire.OpsConnection, 0)}
	if scope != "" && scope != "user" && scope != "team" && scope != "org" {
		return view, mcpFailure("mcp_input_invalid", "scope")
	}
	e, err := a.resolveMCP(ctx, member)
	if err != nil {
		return view, err
	}
	type item struct {
		svc     mcpService
		binding mcpBinding
		entry   ext.OpsCatalogEntry
	}
	var items []item
	for _, svc := range e.services {
		entry, found := a.opsCatalogEntryFor(ctx, svc)
		if !found || scope != "" && scope != string(svc.Scope) || pick.only != "" && pick.only != svc.ID || !a.opsConnectable(ctx, svc) {
			continue
		}
		access, binding, err := e.serviceAccess(ctx, svc)
		if err != nil {
			return view, err
		}
		if access == "shadowed" || access == "revoked" {
			continue
		}
		items = append(items, item{svc, binding, entry})
	}
	view.Connections = make([]wire.OpsConnection, len(items))
	var group sync.WaitGroup
	for i, item := range items {
		group.Go(func() {
			if a.opsReadDenied(ctx, who, item.svc, "kite_get_ops_overview", nil) {
				view.Connections[i] = wire.OpsConnection{
					Name: item.svc.DisplayName, Policy: item.svc.Policy, Access: "not_allowed",
				}
				return
			}
			view.Connections[i] = a.probeOpsConnection(ctx, member, item.svc, item.binding, item.entry, refresh, pick.names)
		})
	}
	group.Wait()
	for i, item := range items {
		if pick.names && view.Connections[i].Access != "not_allowed" &&
			!slices.ContainsFunc(view.Entries, func(e wire.OpsCatalogEntry) bool { return e.ID == item.entry.ID }) {
			view.Entries = append(view.Entries, a.opsCatalogView(item.entry))
		}
	}
	for i := range view.Connections {
		conn := &view.Connections[i]
		if conn.Resources == nil {
			continue
		}
		resources := *conn.Resources
		resources.Rows = slices.Clone(resources.Rows)
		if err := a.linkOpsServers(ctx, member, conn.ServiceID, resources.Rows); err != nil {
			return view, err
		}
		if svc, err := a.mcp.store.getService(ctx, conn.ServiceID); err == nil {
			a.opsResourceActionCalls(ctx, svc, resources.Rows, member)
		}
		conn.Resources = &resources
	}
	return view, nil
}

func (a *App) opsCatalogEntryFor(ctx context.Context, service mcpService) (ext.OpsCatalogEntry, bool) {
	if service.AddonInstallID == "" {
		return ext.OpsCatalogEntry{}, false
	}
	install, err := a.addons.getInstall(ctx, service.AddonInstallID)
	if err != nil {
		return ext.OpsCatalogEntry{}, false
	}
	manifest, err := install.manifest()
	if err != nil || manifest.Category != "ops" {
		return ext.OpsCatalogEntry{}, false
	}
	return a.opsOverlay(manifest.OpsEntry(install.Source, install.RunKind)), true
}

func (a *App) opsOverlay(entry ext.OpsCatalogEntry) ext.OpsCatalogEntry {
	if a.addonOpsOverlay != nil {
		// An overlay may write into what it is given, and a cached entry is
		// shared by concurrent requests.
		entry.Tools, entry.Auth.Fields = slices.Clone(entry.Tools), slices.Clone(entry.Auth.Fields)
		entry.Standard, entry.Provides = maps.Clone(entry.Standard), slices.Clone(entry.Provides)
		for _, projected := range a.addonOpsOverlay([]ext.OpsCatalogEntry{entry}) {
			if projected.ID == entry.ID {
				return projected
			}
		}
	}
	return entry
}

func opsCredentialSpec(entry ext.OpsCatalogEntry) ext.OpsCredentialSpec {
	spec := ext.OpsCredentialSpec{Type: entry.Auth.CredentialType, Fields: make(map[string]string, len(entry.Auth.Fields))}
	for _, field := range entry.Auth.Fields {
		spec.Fields[field.Key] = field.VaultField
	}
	return spec
}

func (a *App) opsCatalogCandidate(ctx context.Context, name string) (addonCandidate, ext.OpsCatalogEntry, error) {
	candidate, err := a.readAddonDetail(ctx, addonInstallInput{Name: name})
	if err != nil {
		return candidate, ext.OpsCatalogEntry{}, err
	}
	if candidate.Manifest.Category != "ops" || !opsNeedsConnection(candidate.Manifest) {
		return candidate, ext.OpsCatalogEntry{}, mcpFailure("ops_catalog_unknown", "catalogId")
	}
	entry, ok := a.opsEntryOf(candidate)
	if !ok {
		return candidate, entry, mcpFailure("plugin_run_location_not_allowed", "")
	}
	return candidate, entry, nil
}

// opsEntryOf is the one projection of a service that is not connected yet, for
// the web and for agents. False when there is nothing to connect or nowhere to run.
func (a *App) opsEntryOf(candidate addonCandidate) (ext.OpsCatalogEntry, bool) {
	options := addonRunOptions(candidate)
	if candidate.Manifest.Category != "ops" || !opsNeedsConnection(candidate.Manifest) || len(options) == 0 {
		return ext.OpsCatalogEntry{}, false
	}
	return a.opsOverlay(candidate.Manifest.OpsEntry(wire.PluginSource(candidate.Release.Source), options[0])), true
}

func (a *App) probeOpsConnection(ctx context.Context, member string, svc mcpService, binding mcpBinding, entry ext.OpsCatalogEntry, refresh, namesOnly bool) wire.OpsConnection {
	key := opsOverviewKey{member: member, service: svc.ID, serviceRev: svc.UpdatedAt, bindingRev: binding.version()}
	cache := &a.mcp.overview
	now := time.Now()
	cache.mu.Lock()
	old := cache.rows[key]
	cache.mu.Unlock()
	if !refresh && now.Before(old.until) {
		view := old.connection
		view.PolicyEditable = a.opsPolicyEditable(ctx, member, svc)
		return view
	}
	view := a.opsConnectionView(ctx, member, svc)
	if namesOnly {
		view.Pending = true
		return view
	}
	egressOffline := false
	view.ExpiresAt = rfc3339Milli(connectionDeadline(svc, binding))
	if svc.EgressMachineID != "" {
		view.Egress = &wire.OpsEgress{MachineID: svc.EgressMachineID, MachineName: a.machineDisplayName(svc.EgressMachineID)}
		state, _, _ := a.machineEgressState(svc)
		view.Egress.Online = state == "online"
		egressOffline = state == "offline"
	}
	connects := false
	if svc.AddonInstallID != "" {
		install, err := a.addons.getInstall(ctx, svc.AddonInstallID)
		if err == nil {
			manifest, readErr := install.manifest()
			connects = readErr == nil && manifest.Connect != nil
		}
		if err == nil && install.RunKind == "machine" {
			machineID := install.RunMachineID.String
			online := a.hub != nil && a.hub.DaemonOnline(machineID)
			view.Egress = &wire.OpsEgress{MachineID: machineID, MachineName: a.machineDisplayName(machineID), Online: online}
			egressOffline = !online
		}
	}
	if svc.State == "disabled" {
		view.Health = "disabled"
		return view
	}
	request := ctx
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, addonTimeLimitKey{}, opsProbeCallSeconds), opsProbeTimeout)
	defer cancel()
	callID := newOpsID(now)
	ctx = a.opsCredentialContext(ctx, svc, callID)
	credential, current, err := a.credentialFor(ctx, svc, member, 0)
	if err != nil {
		view.Health, view.HealthCode = deriveHealth(svc, binding, view, err, now, egressOffline, connects)
		return view
	}
	defer credential.Ops.Close()
	var probeErr error
	var group sync.WaitGroup
	call := func(tool string, args json.RawMessage) (json.RawMessage, error) {
		call := opsCall{ID: callID, Member: member, Risk: "read", Via: "internal"}
		result, err := a.executeAddonTool(ctx, call, svc, mcpCatalogTool{Name: tool, Risk: "read"}, args, false, credential, current, nil)
		if err != nil {
			return nil, err
		}
		var frame struct {
			Data json.RawMessage `json:"structuredContent"`
		}
		if json.Unmarshal(result, &frame) != nil || !json.Valid(frame.Data) {
			return nil, errMCPBadResponse
		}
		return frame.Data, nil
	}
	if entry.Probe != "" {
		group.Go(func() {
			var raw json.RawMessage
			raw, probeErr = call(entry.Probe, nil)
			view.Account = opsAccountName(raw)
		})
	}
	if tool := entry.Standard["billing"]; tool != "" {
		group.Go(func() {
			raw, err := call(tool, nil)
			billing := wire.OpsBilling{Status: opsBlockStatus(err), FetchedAt: now.UTC().Format(time.RFC3339)}
			if err == nil {
				if json.Unmarshal(raw, &billing) != nil {
					billing.Status = "unreachable"
				}
			}
			if billing.Status == "unreachable" && old.connection.Billing != nil {
				billing = *old.connection.Billing
				billing.Status = "unreachable"
			}
			view.Billing = &billing
		})
	}
	if tool := entry.Standard["resources"]; tool != "" {
		group.Go(func() {
			scheme, regional := a.opsRegionsDeclared(ctx, svc.ID, tool)
			var args json.RawMessage
			if regional {
				// Only the default region until the user asks for the others.
				args, _ = json.Marshal(map[string]string{"region": scheme.Default})
			}
			raw, err := call(tool, args)
			resources := wire.OpsResources{Rows: []wire.OpsResource{}, FetchedAt: now.UTC().Format(time.RFC3339)}
			var named json.RawMessage
			if err == nil {
				if named, err = decodeOpsResources(raw, &resources); err != nil {
					err = errMCPBadResponse
				}
			}
			clearOpsActionCalls(resources.Rows)
			resources.Code = ""
			if err != nil {
				if old.connection.Resources != nil {
					resources = *old.connection.Resources
				}
				resources.Status = opsBlockStatus(err)
				resources.Code = opsFailureCode(err)
			}
			if regional {
				opsRegionAnswer(&resources, scheme, scheme.Default, "", true, named, err)
			}
			view.Resources = &resources
		})
	}
	group.Wait()
	view.Health, view.HealthCode = deriveHealth(svc, binding, view, probeErr, now, egressOffline, connects)
	// A caller that left made these failures itself; nobody else should read them.
	if request.Err() != nil {
		return view
	}
	cache.mu.Lock()
	if cache.rows == nil {
		cache.rows = make(map[opsOverviewKey]opsCachedConnection)
	}
	if len(cache.rows) >= 2048 {
		for cacheKey, value := range cache.rows {
			if now.Sub(value.until) > 5*time.Minute {
				delete(cache.rows, cacheKey)
			}
		}
	}
	// An entry that lasts longer came from a probe that started later.
	until := now.Add(time.Minute)
	if len(cache.rows) < 2048 && !cache.rows[key].until.After(until) {
		cache.rows[key] = opsCachedConnection{until: until, connection: view}
	}
	cache.mu.Unlock()
	return view
}

func (a *App) opsPolicyEditable(ctx context.Context, actor string, svc mcpService) bool {
	_, _, err := a.mcpManageScope(ctx, actor, svc.Scope, svc.ScopeID)
	return err == nil
}

func (a *App) opsConnectionView(ctx context.Context, actor string, svc mcpService) wire.OpsConnection {
	writeMode := svc.Policy.Write
	if writeMode == "off" {
		writeMode = "ask"
	}
	return wire.OpsConnection{
		ServiceID: svc.ID, CatalogID: svc.CatalogID, Name: svc.DisplayName, Scope: string(svc.Scope),
		WriteMode: writeMode, Policy: svc.Policy, PolicyEditable: a.opsPolicyEditable(ctx, actor, svc),
	}
}

func (a *App) opsReadDenied(ctx context.Context, who *mcpCaller, svc mcpService, name string, args json.RawMessage) bool {
	if who == nil {
		return false
	}
	tool := mcpCatalogTool{Name: name, Risk: "read"}
	call := a.opsAgentCall(*who, svc, tool, args)
	if opsGate(svc, tool, call.Via, who.attended, true) != opsDeny {
		return false
	}
	a.recordDeniedOpsCall(ctx, call, "ops_not_allowed")
	return true
}

func opsAccountName(raw json.RawMessage) string {
	var value struct {
		Account string `json:"account"`
		Login   string `json:"login"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	if value.Account == "" {
		value.Account = value.Login
	}
	if value.Account == "" {
		for _, content := range value.Content {
			var user struct{ Login string }
			if json.Unmarshal([]byte(content.Text), &user) == nil && user.Login != "" {
				value.Account = user.Login
				break
			}
		}
	}
	if _, domain, found := strings.Cut(value.Account, "@"); found {
		return "…" + "@" + domain
	}
	return mcpTrimRunes(value.Account, 255)
}

// deriveHealth sums a connection up. connects says the plugin declares how its
// account is connected (1.2 on): only then does a missing permission mean that
// the key itself was accepted.
func deriveHealth(svc mcpService, binding mcpBinding, view wire.OpsConnection, probeErr error, now time.Time, egressOffline, connects bool) (string, string) {
	if svc.State == "disabled" {
		return "disabled", ""
	}
	code := opsFailureCode(probeErr)
	if connects && binding.State != "expired" && code == "ops_permission_denied" {
		return "partial", code
	}
	if binding.State == "expired" || code == "mcp_binding_expired" || code == "mcp_credential_gone" || code == "credential_rejected" || code == "ops_permission_denied" ||
		mcpUpstreamStatus(probeErr, http.StatusUnauthorized) || mcpUpstreamStatus(probeErr, http.StatusForbidden) {
		return "auth_failed", code
	}
	if code == "mcp_binding_required" {
		return "needs_binding", code
	}
	if code == "ops_credential_unusable" {
		return "needs_you", "credential_unusable"
	}
	var needsYou ext.OpsNeedsYou
	if errors.As(probeErr, &needsYou) {
		switch needsYou.Reason {
		case "sync", "escrow", "approval", "ai_access", "connect":
			return "needs_you", needsYou.Reason
		}
		return "needs_you", code
	}
	if code == "ops_needs_presence" {
		return "needs_you", code
	}
	if code == "mcp_vault_unreachable" {
		return "unreachable", code
	}
	if egressOffline {
		return "unreachable", "egress_offline"
	}
	if view.Billing != nil && view.Billing.Status == "unreachable" {
		return "partial", ""
	}
	if probeErr != nil || view.Egress != nil && !view.Egress.Online {
		return "unreachable", code
	}
	if connectExpiring(connectionDeadline(svc, binding), binding.ConnectedAt, now.UnixMilli()) {
		return "credential_expiring", ""
	}
	if view.Billing != nil && view.Billing.Status == "ok" && view.Billing.Balance != nil && view.Billing.Forecast != nil &&
		view.Billing.Balance.Currency == view.Billing.Forecast.Currency && view.Billing.Balance.AmountMinor <= view.Billing.Forecast.AmountMinor {
		return "balance_low", ""
	}
	if view.Resources != nil && view.Resources.Status == "permission_denied" {
		return "partial", "ops_permission_denied"
	}
	if view.Resources != nil && view.Resources.Status == "unreachable" {
		return "partial", view.Resources.Code
	}
	if view.Billing != nil && view.Billing.Status == "permission_denied" {
		return "partial", "ops_permission_denied"
	}
	return "ok", ""
}

func opsBlockStatus(err error) string {
	if err == nil {
		return "ok"
	}
	if opsFailureCode(err) == "ops_permission_denied" {
		return "permission_denied"
	}
	return "unreachable"
}

func (a *App) visibleOpsConnection(ctx context.Context, member, id string) (mcpService, mcpBinding, ext.OpsCatalogEntry, error) {
	e, err := a.resolveMCP(ctx, member)
	if err != nil {
		return mcpService{}, mcpBinding{}, ext.OpsCatalogEntry{}, err
	}
	for _, svc := range e.services {
		if svc.ID != id {
			continue
		}
		entry, defined := a.opsCatalogEntryFor(ctx, svc)
		access, binding, err := e.serviceAccess(ctx, svc)
		if err != nil {
			return svc, binding, entry, err
		}
		if defined && access != "shadowed" && access != "revoked" {
			return svc, binding, entry, nil
		}
	}
	return mcpService{}, mcpBinding{}, ext.OpsCatalogEntry{}, mcpFailure("mcp_service_not_found", "")
}

// opsResourceQuery is what a caller asks of a service's resources, the same for
// the web and for agents.
type opsResourceQuery struct {
	Kind         string `json:"kind"`
	Cursor       string `json:"cursor"`
	Region       string `json:"region"`
	OtherRegions string `json:"otherRegions"`
}

func (a *App) opsResources(ctx context.Context, member, id string, query opsResourceQuery, who *mcpCaller) (wire.OpsResources, error) {
	var view wire.OpsResources
	kind, cursor := query.Kind, query.Cursor
	svc, binding, entry, err := a.visibleOpsConnection(ctx, member, id)
	if err != nil {
		return view, err
	}
	args := map[string]string{}
	if kind != "" {
		args["kind"] = kind
	}
	if cursor != "" {
		args["cursor"] = cursor
	}
	raw, _ := json.Marshal(args)
	if a.opsReadDenied(ctx, who, svc, "kite_list_ops_resources", raw) {
		return wire.OpsResources{
			Status: "permission_denied", Code: "ops_permission_denied", Rows: []wire.OpsResource{},
			Name: svc.DisplayName, Policy: &svc.Policy, Access: "not_allowed",
		}, nil
	}
	name := entry.Standard["resources"]
	if name == "" {
		return wire.OpsResources{Status: "unsupported", Rows: []wire.OpsResource{}}, nil
	}
	svc, tool, err := a.authorizeOpsTool(ctx, member, svc.ID, name, false)
	if err != nil {
		return view, err
	}
	// A service that cannot list its regions is read as before: region and
	// otherRegions are not passed on.
	scheme, regional := opsRegionsOf(tool)
	var others opsRegionCursor
	region := ""
	if regional && kind != "" && !slices.Contains(scheme.Kinds, kind) {
		return view, mcpFailure("mcp_input_invalid", "kind")
	}
	switch {
	case !regional:
	case query.OtherRegions != "":
		var valid bool
		if others, valid = decodeOpsRegionCursor(query.OtherRegions, kind, scheme.Kinds); !valid || query.Region != "" || cursor != "" {
			return view, mcpFailure("mcp_input_invalid", "otherRegions")
		}
		args["otherRegions"] = query.OtherRegions
		raw, _ = json.Marshal(args)
	default:
		region = cmp.Or(query.Region, scheme.Default)
		args["region"] = region
		raw, _ = json.Marshal(args)
	}
	var call opsCall
	if who == nil {
		call = newOpsCall(member, "", "", "web", raw)
		call.setTool(svc, tool, raw)
	} else {
		call = a.opsAgentCall(*who, svc, tool, raw)
	}
	if others.State != "" {
		view, err = a.readOtherRegions(ctx, svc, tool, call, scheme, others)
		if err != nil {
			return view, err
		}
		return view, a.completeOpsRows(ctx, member, svc, view.Rows)
	}
	call.Status = "running"
	if err := insertOpsCall(ctx, a.opsCalls().db, call); err != nil {
		return view, err
	}
	// The rows are read from the whole result; only the record is cut.
	result, executionErr := a.runOpsTool(ctx, call, svc, tool, raw, false)
	var named json.RawMessage
	var badAnswer error
	outcome := executionErr
	if executionErr == nil {
		// An answer that says nothing was read is not a successful read.
		if named, badAnswer = decodeOpsAnswer(result, &view); badAnswer == nil {
			outcome = opsNothingRead(len(view.Rows), opsRegionEntry(region, nil, view, nil))
		}
	}
	if err := a.recordOpsOutcome(ctx, &call, boundOpsResult(result, false, opsResultMaxBytes), outcome, "running"); err != nil {
		return view, err
	}
	first := query.Region == "" && cursor == ""
	if executionErr != nil {
		view, err = opsResourcesFailure(executionErr)
		if err == nil && regional {
			opsRegionAnswer(&view, scheme, region, kind, first, nil, executionErr)
		}
		return view, err
	}
	if badAnswer != nil {
		return view, badAnswer
	}
	view.Code = ""
	if regional {
		opsRegionAnswer(&view, scheme, region, kind, first, named, nil)
	}
	if err := a.completeOpsRows(ctx, member, svc, view.Rows); err != nil {
		return view, err
	}
	// The cached overview holds the first page of the default region.
	if kind == "" && cursor == "" && view.Status == "ok" && region == scheme.Default {
		key := opsOverviewKey{member: member, service: svc.ID, serviceRev: svc.UpdatedAt, bindingRev: binding.version()}
		cache := &a.mcp.overview
		cache.mu.Lock()
		if old, found := cache.rows[key]; found && old.connection.Health == "partial" && old.connection.Resources != nil &&
			(old.connection.Resources.Status == "unreachable" || old.connection.Resources.Status == "permission_denied") {
			fresh := view
			fresh.Rows = slices.Clone(view.Rows)
			fresh.OtherRegions = cmp.Or(old.connection.Resources.OtherRegions, fresh.OtherRegions)
			old.connection.Resources = &fresh
			old.connection.Health, old.connection.HealthCode = deriveHealth(svc, binding, old.connection, nil, time.Now(), false, false)
			cache.rows[key] = old
		}
		cache.mu.Unlock()
	}
	return view, nil
}

func (a *App) opsTestConnection(ctx context.Context, who *mcpCaller, member, id string) (wire.OpsConnection, error) {
	svc, binding, entry, err := a.visibleOpsConnection(ctx, member, id)
	if err != nil {
		return wire.OpsConnection{}, err
	}
	if !slices.Contains(entry.Provides, "health") {
		return wire.OpsConnection{}, mcpFailure("mcp_tool_unknown", "")
	}
	if a.opsReadDenied(ctx, who, svc, "kite_test_ops_connection", nil) {
		return wire.OpsConnection{}, mcpFailure("ops_not_allowed", "")
	}
	view := a.probeOpsConnection(ctx, member, svc, binding, entry, true, false)
	if view.Health == "ok" {
		a.settleOpsConnectCards(ctx, member, svc.CatalogID)
	}
	return view, nil
}

// completeOpsRows adds to rows read from a plugin what only the relay knows.
func (a *App) completeOpsRows(ctx context.Context, member string, svc mcpService, rows []wire.OpsResource) error {
	clearOpsActionCalls(rows)
	if err := a.linkOpsServers(ctx, member, svc.ID, rows); err != nil {
		return err
	}
	a.opsResourceActionCalls(ctx, svc, rows, member)
	return nil
}

func clearOpsActionCalls(rows []wire.OpsResource) {
	for i := range rows {
		rows[i].ActionCalls = nil
	}
}

func (a *App) opsResourceActionCalls(ctx context.Context, svc mcpService, rows []wire.OpsResource, member string) {
	if svc.AddonInstallID == "" || len(rows) == 0 {
		return
	}
	install, err := a.addons.getInstall(ctx, svc.AddonInstallID)
	if err != nil || install.Source != "official" && install.Source != "builtin" {
		return
	}
	manifest, err := install.manifest()
	if err != nil {
		return
	}
	locale := string(a.accountAgentLocale(member))
	catalogID := svc.CatalogID
	if catalogID == "" {
		catalogID = install.Name
	}
	for i := range rows {
		row := &rows[i]
		row.ActionCalls = nil
		var calls []wire.OpsResourceActionCall
		if manifest.Protocol == "1.0" {
			// compat: K1 (scripts/guards/transitions.md) — 1.0 ops plugins keep
			// their legacy resource actions until 0.54.0.
			calls = legacyOpsActionCalls(install, manifest, catalogID, row, locale)
		} else {
			calls = a.manifestOpsActionCalls(install, manifest, row, locale)
		}
		if len(calls) > 0 {
			row.ActionCalls = calls
		}
	}
}

func (a *App) manifestOpsActionCalls(install addonInstall, manifest *addon.Manifest, row *wire.OpsResource, locale string) []wire.OpsResourceActionCall {
	var calls []wire.OpsResourceActionCall
	for _, name := range slices.Sorted(maps.Keys(manifest.Tools)) {
		tool := manifest.Tools[name]
		if tool.Internal || tool.ResourceAction == nil {
			continue
		}
		if !slices.Contains(tool.ResourceAction.Kinds, row.Kind) {
			continue
		}
		args, err := resourceActionArguments(tool.ResourceAction.Arguments, *row)
		if err != nil {
			continue
		}
		calls = append(calls, wire.OpsResourceActionCall{
			Action: tool.ResourceAction.Action, Tool: install.ToolPrefix + "_" + name,
			Risk: tool.Risk, Label: opsActionLabelLocalized(wire.LocalText(tool.Label), locale), Arguments: args,
		})
	}
	return calls
}

func resourceActionArguments(template map[string]json.RawMessage, row wire.OpsResource) (json.RawMessage, error) {
	values := make(map[string]json.RawMessage, len(template))
	for key, raw := range template {
		var literal string
		if json.Unmarshal(raw, &literal) == nil && strings.HasPrefix(literal, "$") {
			switch literal {
			case "$id":
				literal = row.ID
			case "$name":
				literal = row.Name
			case "$region":
				literal = row.Region
			case "$kind":
				literal = row.Kind
			default:
				return nil, errors.New("unknown placeholder")
			}
			encoded, _ := json.Marshal(literal)
			values[key] = encoded
			continue
		}
		values[key] = raw
	}
	if len(values) == 0 {
		return json.RawMessage(`{}`), nil
	}
	return json.Marshal(values)
}

func legacyOpsActionCalls(install addonInstall, manifest *addon.Manifest, catalogID string, row *wire.OpsResource, locale string) []wire.OpsResourceActionCall {
	var calls []wire.OpsResourceActionCall
	add := func(action, toolName string, args map[string]any) {
		tool, found := manifest.Tools[toolName]
		if !found || tool.Internal {
			return
		}
		raw, err := json.Marshal(args)
		if err != nil {
			return
		}
		calls = append(calls, wire.OpsResourceActionCall{
			Action: action, Tool: install.ToolPrefix + "_" + toolName, Risk: tool.Risk,
			Label: opsActionLabelLocalized(wire.LocalText(tool.Label), locale), Arguments: raw,
		})
	}
	for _, action := range row.Actions {
		switch action {
		case "start", "stop":
			toolName := action + "_server"
			if catalogID == "volcengine" {
				add(action, toolName, map[string]any{"instanceId": row.ID, "region": row.Region})
			} else {
				add(action, toolName, map[string]any{"id": row.ID, "kind": row.Kind})
			}
		case "delete":
			if catalogID == "postmark" && row.Kind == "mail_domain" {
				id, err := strconv.ParseInt(row.ID, 10, 64)
				if err != nil || id <= 0 {
					continue
				}
				add(action, "delete_domain", map[string]any{"domainId": id})
				continue
			}
			if catalogID == "volcengine" {
				add(action, "delete_"+row.Kind, map[string]any{"instanceId": row.ID, "region": row.Region})
			} else {
				add(action, "delete_"+row.Kind, map[string]any{"id": row.ID, "kind": row.Kind})
			}
		}
	}
	return calls
}

func opsActionLabelLocalized(label wire.LocalText, locale string) string {
	value := label.ZH
	if locale == "en" && label.EN != "" || value == "" {
		value = label.EN
	}
	if utf8.RuneCountInString(value) > 120 {
		value = string([]rune(value)[:120])
	}
	return value
}
