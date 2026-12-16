package relay

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/internal/addonsig"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/addonhost"
	"github.com/lumenlanai/kite/lib/dialpolicy"
	"github.com/lumenlanai/kite/lib/release"
	"github.com/lumenlanai/kite/wire"
)

const addonArchiveLimit = 20 << 20

type addonInstallInput struct {
	Name           string           `json:"name,omitempty"`
	Version        string           `json:"version,omitempty"`
	URL            string           `json:"url,omitempty"`
	InspectID      string           `json:"inspectId,omitempty"`
	PreviewHash    string           `json:"previewHash,omitempty"`
	RunOn          wire.PluginRunOn `json:"runOn"`
	Policy         wire.OpsPolicy   `json:"policy"`
	Scope          wire.MCPSource   `json:"scope"`
	ScopeID        string           `json:"scopeId,omitempty"`
	CredentialID   string           `json:"credentialId,omitempty"`
	IdempotencyKey string           `json:"idempotencyKey,omitempty"`
	Reason         string           `json:"reason,omitempty"`
	defaultInstall bool
}

type addonCandidate struct {
	Release  addon.Release
	Origin   string
	Manifest *addon.Manifest
	Skill    string
}

var addonToolName = regexp.MustCompile(`^[a-z][a-z0-9_]{1,40}$`)

func addonRunOptions(candidate addonCandidate) []string {
	for _, server := range candidate.Manifest.Servers {
		if server.Command != "" {
			switch candidate.Release.Source {
			case "builtin":
				return []string{"machine"}
			case "third_party":
				return []string{"machine"}
			default:
				return []string{"machine", "cloud"}
			}
		}
	}
	return []string{"remote"}
}

func (a *App) inspectAddon(ctx context.Context, actor string, input addonInstallInput) (wire.PluginInstallPreview, error) {
	if !a.opsEnabled() {
		return wire.PluginInstallPreview{}, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	scope, scopeID, err := mcpScopeArgs(actor, input.Scope, input.ScopeID)
	if err != nil {
		return wire.PluginInstallPreview{}, err
	}
	if err := a.addons.ready(); err != nil {
		return wire.PluginInstallPreview{}, addonLoadProblem(err)
	}
	candidate, err := a.resolveAddonCandidate(ctx, input)
	if err != nil {
		return wire.PluginInstallPreview{}, err
	}
	source := wire.PluginSource(candidate.Release.Source)
	if err := a.addonCanClaim(candidate.Manifest, source, scope, scopeID, "", false); err != nil {
		return wire.PluginInstallPreview{}, err
	}
	return candidate.preview(input), nil
}

func (c addonCandidate) preview(input addonInstallInput) wire.PluginInstallPreview {
	manifest := c.Manifest
	listing := wire.PluginListing{
		Name: manifest.Name, DisplayName: wire.LocalText(manifest.DisplayName), Description: manifest.Description,
		Category: manifest.Category, Version: manifest.Version, Source: wire.PluginSource(c.Release.Source),
	}
	locator, _ := json.Marshal(addonInstallInput{Name: input.Name, Version: input.Version, URL: input.URL})
	frozen, _ := json.Marshal(c.Release)
	contents, _ := json.Marshal(c.Manifest)
	return wire.PluginInstallPreview{
		InspectID: base64.RawURLEncoding.EncodeToString(locator), Listing: listing,
		Permissions: manifest.Permissions(addonRunOptions(c)), Signed: c.Release.Source != "third_party",
		SHA256: c.Release.ManifestSHA256, PreviewHash: opsDigest(frozen, contents, []byte(c.Skill)),
	}
}

func (a *App) installAddon(ctx context.Context, who mcpCaller, input addonInstallInput) (wire.PluginInstallResult, error) {
	actor := who.member
	scope, scopeID, err := a.mcpManageScope(ctx, actor, input.Scope, input.ScopeID)
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	if input.IdempotencyKey == "" || len(input.IdempotencyKey) > 128 || input.PreviewHash == "" {
		return wire.PluginInstallResult{}, addonProblem{Code: "mcp_input_invalid", Field: "idempotencyKey"}
	}
	if !a.opsEnabled() {
		return wire.PluginInstallResult{}, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	if input.InspectID != "" {
		var request addonInstallInput
		locator, err := base64.RawURLEncoding.DecodeString(input.InspectID)
		if err != nil || len(locator) > 4096 || json.Unmarshal(locator, &request) != nil {
			return wire.PluginInstallResult{}, addonProblem{Code: "mcp_input_invalid", Field: "inspectId"}
		}
		input.Name, input.Version, input.URL = request.Name, request.Version, request.URL
	}
	candidate, err := a.resolveAddonCandidate(ctx, input)
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	if candidate.preview(input).PreviewHash != input.PreviewHash {
		return wire.PluginInstallResult{}, addonProblem{Code: "plugin_preview_stale"}
	}
	source := wire.PluginSource(candidate.Release.Source)
	if source != "third_party" {
		if _, err := a.addons.getRevocation(ctx, candidate.Manifest.Name, candidate.Manifest.Version); err == nil {
			return wire.PluginInstallResult{}, addonProblem{Code: "plugin_revoked"}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return wire.PluginInstallResult{}, err
		}
	}
	if policy := installedProvider[ext.AddonPolicy](a.plugins, personalAddonPolicy{}); source == "third_party" &&
		!policy.ThirdPartyAllowed(ctx, scope, scopeID, actor) {
		return wire.PluginInstallResult{}, addonProblem{Code: "plugin_run_location_not_allowed"}
	}
	runOn := input.RunOn
	options := addonRunOptions(candidate)
	if runOn.Kind == "" && len(options) == 1 && options[0] == "remote" {
		runOn.Kind = "remote"
	}
	if !slices.Contains(options, runOn.Kind) || (runOn.Kind == "machine") != (runOn.MachineID != "") {
		return wire.PluginInstallResult{}, addonProblem{Code: "plugin_run_location_not_allowed"}
	}
	if err := a.authorizeAddonRunOn(actor, runOn); err != nil {
		return wire.PluginInstallResult{}, err
	}
	suggestion, err := a.addonCredentialSuggestion(ctx, actor, scope, candidate, input.CredentialID)
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	serviceID := addonServiceID(actor, input.IdempotencyKey)
	existing, err := a.addonInstallNamed(ctx, scope, scopeID, candidate.Manifest.Name)
	if err == nil {
		return a.existingAddonResult(ctx, who, existing, candidate, suggestion)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return wire.PluginInstallResult{}, err
	}
	if err := a.addonCanClaim(candidate.Manifest, source, scope, scopeID, "", false); err != nil {
		return wire.PluginInstallResult{}, err
	}
	policy := input.Policy
	if policy == (wire.OpsPolicy{}) {
		policy = defaultOpsPolicy()
	}
	policy, _, err = opsPolicyInput(policy)
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	now := time.Now().UTC()
	id := "ad_" + newOpsID(now)[3:]
	manifestJSON, err := json.Marshal(candidate.Manifest)
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	artifacts, err := json.Marshal(candidate.Release.Artifacts)
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	install := addonInstall{
		ID: id, Scope: scope, ScopeID: scopeID, Name: candidate.Manifest.Name, ToolPrefix: candidate.Manifest.ToolPrefix,
		Version: candidate.Manifest.Version, Source: source, Origin: candidate.Origin,
		ManifestSHA256: candidate.Release.ManifestSHA256, ManifestJSON: manifestJSON, ArtifactsJSON: artifacts,
		RunKind: runOn.Kind, RunMachineID: mcpNullableString(runOn.MachineID), State: "installing", InstalledBy: actor,
		CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
		PrepareID: mcpNullableString(newOpsID(now)[3:]),
	}
	service := mcpService{
		ID: serviceID, AddonInstallID: id, Name: install.ToolPrefix, DisplayName: addOnLabel(candidate.Manifest.DisplayName),
		Scope: scope, ScopeID: scopeID, State: "disabled", AuthKind: "none", Policy: policy,
		CreatedBy: actor, CreatedAt: install.CreatedAtMS, UpdatedAt: install.UpdatedAtMS,
	}
	service = addonServiceOf(service, install, candidate.Manifest)
	waitingForBinding := install.RunKind == "remote" && service.AuthKind == "token"
	if waitingForBinding {
		install.PrepareID = sql.NullString{}
		install.Code = mcpNullableString("mcp_binding_required")
	}
	key := addonPrefixKey{scope: scope, scopeID: scopeID, prefix: install.ToolPrefix}
	if err := a.addons.claim(key, addon.PrefixConflict{InstallID: id, ServiceID: serviceID}); err != nil {
		return wire.PluginInstallResult{}, addonLoadProblem(err)
	}
	return a.commitAddonInstall(ctx, who, install, service, candidate, suggestion, input.defaultInstall)
}

func addonServiceOf(service mcpService, install addonInstall, manifest *addon.Manifest) mcpService {
	service.Name, service.DisplayName = install.ToolPrefix, addOnLabel(manifest.DisplayName)
	service.Endpoint, service.AuthKind = "", "none"
	service.Auth.TokenHeader, service.Auth.TokenPrefix = "", ""
	for _, name := range slices.Sorted(maps.Keys(manifest.Servers)) {
		server := manifest.Servers[name]
		if server.URL != "" {
			service.Endpoint = server.URL
			break
		}
	}
	service.CatalogID = ""
	if manifest.Category == "ops" && install.Source == "official" {
		service.CatalogID = install.Name
	}
	if creds := manifest.Credentials; creds != nil && creds.FirstParty == nil {
		service.AuthKind = "token"
		if creds.Header != nil {
			service.Auth.TokenHeader, service.Auth.TokenPrefix = creds.Header.Name, creds.Header.Prefix
		}
	}
	return service
}

func (a *App) commitAddonInstall(ctx context.Context, who mcpCaller, install addonInstall, service mcpService, candidate addonCandidate,
	suggestion *wire.OpsCredentialRef, defaultInstall bool) (wire.PluginInstallResult, error) {
	err := a.addons.insertInstall(ctx, install, func(tx *sql.Tx) (string, error) {
		if err := insertMCPService(ctx, tx, service, nil); err != nil {
			return "", err
		}
		if candidate.Skill != "" {
			err := insertMCPSkill(ctx, tx, mcpSkill{
				ID: "skill_" + newOpsID(time.Now())[3:], Name: install.Name, AddonInstallID: install.ID, Scope: install.Scope, ScopeID: install.ScopeID,
				Title: service.DisplayName, Summary: candidate.Manifest.Description, Body: candidate.Skill,
				ToolRefs: []string{}, State: "disabled", Version: 1, CreatedBy: who.member, UpdatedBy: who.member,
				CreatedAt: install.CreatedAtMS, UpdatedAt: install.UpdatedAtMS,
			})
			if err != nil {
				return "", err
			}
		}
		if defaultInstall {
			call := newOpsCall(who.member, "", "", "internal", json.RawMessage(`{}`))
			call.ServiceID, call.Tool, call.Scope, call.ScopeID = service.ID, addonDefaultInstallOp, install.Scope, install.ScopeID
			call.Risk, call.Status, call.AddonVersion = "write", "succeeded", install.Version
			call.FinishedAt = call.CreatedAt
			if err := insertOpsCall(ctx, tx, call); err != nil {
				return "", err
			}
		}
		return service.ID, nil
	})
	if err != nil {
		a.addons.release(addonPrefixKey{scope: install.Scope, scopeID: install.ScopeID, prefix: install.ToolPrefix}, install.ID)
		if mcpDuplicate(err) {
			if existing, readErr := a.addonInstallNamed(ctx, install.Scope, install.ScopeID, install.Name); readErr == nil {
				return a.existingAddonResult(ctx, who, existing, candidate, suggestion)
			}
			conflictingService := a.mcp.store.serviceScopeNameID(ctx, install.Scope, install.ScopeID, install.ToolPrefix)
			return wire.PluginInstallResult{}, addonProblem{Code: "plugin_prefix_taken", ServiceID: conflictingService}
		}
		return wire.PluginInstallResult{}, err
	}
	view := a.addonView(ctx, who.member, install, service, candidate.Manifest)
	result := wire.PluginInstallResult{Status: "installed", Plugin: &view}
	if install.Code.String == "mcp_binding_required" {
		result.ConnectCard = a.openAddonConnectCard(ctx, who, install, service, suggestion)
	} else {
		go a.prepareAddon(a.backgroundParent(), install, service, candidate.Manifest)
	}
	return result, nil
}

func (a *App) addonCredentialSuggestion(ctx context.Context, actor string, scope wire.MCPSource, candidate addonCandidate, id string) (*wire.OpsCredentialRef, error) {
	if id == "" {
		return nil, nil
	}
	creds := candidate.Manifest.Credentials
	if !opsCredentialIDRe.MatchString(id) || creds == nil || creds.FirstParty != nil ||
		candidate.Release.Source != "official" {
		return nil, addonProblem{Code: "mcp_input_invalid", Field: "credentialId"}
	}
	return a.checkOpsCredentialSuggestion(ctx, actor, candidate.Manifest.Name, scope, id)
}

type personalAddonPolicy struct{}

func (personalAddonPolicy) SelfInstall(_ context.Context, scope wire.MCPSource, scopeID, initiator string) string {
	if scope == "user" && scopeID == initiator {
		return "on"
	}
	return "off"
}

func (policy personalAddonPolicy) ThirdPartyAllowed(ctx context.Context, scope wire.MCPSource, scopeID, initiator string) bool {
	return policy.SelfInstall(ctx, scope, scopeID, initiator) == "on"
}

func (policy personalAddonPolicy) InstallApprovers(ctx context.Context, scope wire.MCPSource, scopeID, initiator string) ([]string, error) {
	if policy.SelfInstall(ctx, scope, scopeID, initiator) == "on" {
		return []string{initiator}, nil
	}
	return nil, mcpFailure("ops_not_approver", "")
}

func (a *App) addonInstallNamed(ctx context.Context, scope wire.MCPSource, scopeID, name string) (addonInstall, error) {
	return a.addons.installedNamed(ctx, scope, scopeID, name)
}

func (a *App) addonService(ctx context.Context, install string) (mcpService, error) {
	return a.mcp.store.serviceForAddon(ctx, install)
}

func (a *App) existingAddonResult(ctx context.Context, who mcpCaller, install addonInstall, candidate addonCandidate, suggestion *wire.OpsCredentialRef) (wire.PluginInstallResult, error) {
	service, err := a.addonService(ctx, install.ID)
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	if install.Source != wire.PluginSource(candidate.Release.Source) || install.Origin != candidate.Origin {
		return wire.PluginInstallResult{}, addonProblem{Code: "plugin_prefix_taken", InstallID: install.ID, ServiceID: service.ID}
	}
	manifest, err := install.manifest()
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	view := a.addonView(ctx, who.member, install, service, manifest)
	result := wire.PluginInstallResult{Status: "already_installed", Plugin: &view}
	if view.CredentialState == "needs_binding" && install.Code.String == "mcp_binding_required" {
		result.ConnectCard = a.openAddonConnectCard(ctx, who, install, service, suggestion)
	}
	return result, nil
}

func (a *App) addonView(ctx context.Context, actor string, install addonInstall, service mcpService, manifest *addon.Manifest) wire.PluginView {
	view := wire.PluginView{
		InstallID: install.ID, Kind: "package", Name: install.Name, ToolPrefix: install.ToolPrefix,
		DisplayName: wire.LocalText(manifest.DisplayName), Description: wire.LocalText{ZH: manifest.Description, EN: manifest.Description},
		Category: manifest.Category, Version: install.Version, Source: install.Source, Scope: install.Scope,
		State: install.State, Code: install.Code.String, RunOn: wire.PluginRunOn{Kind: install.RunKind, MachineID: install.RunMachineID.String},
		ServiceID: service.ID, CredentialState: "none", Policy: &service.Policy, AvailableVersion: install.AvailableVersion.String,
		Permissions: manifest.Permissions(addonRunOptions(addonCandidate{Manifest: manifest, Release: addon.Release{Source: string(install.Source)}})),
		Cards:       make([]wire.PluginCard, 0, len(manifest.Cards)),
		Editable:    a.mcpScopePolicy().MCPAdmin(ctx, actor, ext.MCPScopeKind(install.Scope), install.ScopeID),
	}
	if service.AuthKind != "none" {
		view.CredentialState = "needs_binding"
		if binding, err := a.mcpReadBinding(ctx, service.ID, actor); err == nil {
			switch mcpBindingAccess(service, binding, mcpNow()) {
			case "authorized":
				view.CredentialState = "ready"
			case "expired", "revoked":
				view.CredentialState = binding.State
			}
		}
	}
	_ = json.Unmarshal(install.MissingTools, &view.MissingTools)
	_ = json.Unmarshal(install.AvailableDiff, &view.AvailableDiff)
	for _, card := range manifest.Cards {
		view.Cards = append(view.Cards, wire.PluginCard{ID: card.ID, Position: card.Position, Kind: card.Kind, Title: wire.LocalText(card.Title)})
	}
	return view
}

type addonToolCatalog struct {
	tools            []mcpCatalogTool
	ignored, missing []string
	observedServers  map[string]string
}

func (a *App) collectAddonTools(ctx context.Context, install addonInstall, service mcpService, manifest *addon.Manifest, local map[string]json.RawMessage) (addonToolCatalog, error) {
	var result addonToolCatalog
	reported := make(map[string]bool)
	mismatch := addonProblem{Code: "plugin_package_mismatch"}
	for name := range local {
		if manifest.Servers[name].Type != "stdio" {
			return result, mismatch
		}
	}
	for _, name := range slices.Sorted(maps.Keys(manifest.Servers)) {
		server := manifest.Servers[name]
		var rows []mcpCatalogTool
		if server.URL != "" {
			credential, binding, err := a.credentialFor(a.opsCredentialContext(ctx, service, newOpsID(time.Now())), service, install.InstalledBy, 0)
			if err != nil {
				return result, err
			}
			defer credential.Ops.Close()
			prepared, credential, err := a.addonRemoteService(ctx, install, service, manifest, server, install.InstalledBy, credential)
			if err != nil {
				return result, err
			}
			prepared.addonSessionKey = install.Version + "|" + name
			rows, err = a.mcp.upstream.listTools(ctx, prepared, install.InstalledBy, binding.UpdatedAt, credential, true)
			if err != nil {
				return result, err
			}
		} else {
			raw := local[name]
			if len(raw) == 0 || len(raw) > addonhost.MaxListedBytes {
				return result, mismatch
			}
			var cursor string
			var count int
			var err error
			rows, cursor, count, err = mcpToolsFromListPage(raw, service, true, make(map[string]bool), nil)
			if err != nil || cursor != "" || count > addonhost.MaxListedTools {
				return result, mismatch
			}
		}
		for _, tool := range rows {
			definition, declared := manifest.Tools[tool.Name]
			if reported[tool.Name] || declared && definition.Server != name {
				return result, addonProblem{Code: "mcp_input_invalid", Field: "tools." + tool.Name}
			}
			if !addonToolName.MatchString(tool.Name) || len(install.ToolPrefix)+1+len(tool.Name) > 48 {
				result.ignored = append(result.ignored, tool.Name)
				continue
			}
			reported[tool.Name] = true
			tool.ExposedName = install.ToolPrefix + "_" + tool.Name
			tool.Risk, tool.ReadOnly = "unrated", false
			if tool.Access == "" {
				tool.Access = "open"
			}
			if declared {
				tool.Risk, tool.ReadOnly = definition.Risk, definition.Risk == "read"
			} else {
				if result.observedServers == nil {
					result.observedServers = make(map[string]string)
				}
				result.observedServers[tool.Name] = name
			}
			if !definition.Internal {
				result.tools = append(result.tools, tool)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(manifest.Tools)) {
		if !reported[name] {
			result.missing = append(result.missing, name)
		}
	}
	return result, nil
}

type storedAddonManifest struct {
	*addon.Manifest
	ObservedServers map[string]string `json:"observedToolServers,omitempty"`
}

func (install *addonInstall) storeToolCatalog(manifest *addon.Manifest, catalog addonToolCatalog) {
	install.ManifestJSON, _ = json.Marshal(storedAddonManifest{Manifest: manifest, ObservedServers: catalog.observedServers})
	install.MissingTools, _ = json.Marshal(catalog.missing)
	install.IgnoredTools, _ = json.Marshal(catalog.ignored)
}

func (a *App) prepareAddon(parent context.Context, install addonInstall, service mcpService, manifest *addon.Manifest) {
	ctx, cancel := context.WithTimeout(parent, time.Minute)
	defer cancel()
	if install.RunKind == "machine" {
		if err := a.sendMachineAddonPrepare(install); err != nil {
			a.failAddonPrepare(ctx, install, install.Version, opsFailureCode(err))
		}
		return
	}
	var local map[string]json.RawMessage
	if install.RunKind == "cloud" {
		var err error
		local, err = a.prepareRunnerAddon(ctx, install)
		if err != nil {
			a.failAddonPrepare(ctx, install, install.Version, opsFailureCode(err))
			return
		}
	}
	a.finishAddonPrepare(ctx, install, service, manifest, local)
}

func (a *App) finishAddonPrepare(ctx context.Context, install addonInstall, service mcpService, manifest *addon.Manifest, local map[string]json.RawMessage) {
	catalog, err := a.collectAddonTools(ctx, install, service, manifest, local)
	if err != nil {
		a.failAddonPrepare(ctx, install, install.Version, opsFailureCode(err))
		return
	}
	previous := install.UpdatedAtMS
	install.UpdatedAtMS = mcpNow()
	install.PrepareID = sql.NullString{}
	install.State, install.Code = "active", sql.NullString{}
	install.storeToolCatalog(manifest, catalog)
	err = a.addons.updateInstall(ctx, install, previous, func(tx *sql.Tx) error {
		return replaceAddonCatalog(ctx, tx, service.ID, install.ID, "enabled", catalog.tools)
	})
	if err != nil {
		if !errors.Is(err, errAddonInstallChanged) {
			a.log.Warn("unable to commit plugin preparation", zap.String("install", install.ID), zap.Error(err))
		}
		return
	}
	if service.AuthKind == "token" && install.RunKind == "remote" {
		a.settleConnectCards(ctx, install.InstalledBy, "", service.ID)
	}
	a.notifyMCPChanged(ctx, []string{install.InstalledBy})
}

func (a *App) queueBoundRemoteAddon(ctx context.Context, install addonInstall, service mcpService) error {
	if install.RunKind != "remote" || install.State != "installing" ||
		install.PrepareID.Valid || install.Code.String != "mcp_binding_required" {
		return nil
	}
	manifest, err := install.manifest()
	if err != nil {
		return err
	}
	previous := install.UpdatedAtMS
	install.UpdatedAtMS = max(mcpNow(), previous+1)
	install.PrepareID = mcpNullableString(newOpsID(time.Now())[3:])
	install.Code = sql.NullString{}
	if err := a.addons.updateInstall(ctx, install, previous, nil); err != nil {
		if errors.Is(err, errAddonInstallChanged) {
			return nil
		}
		return err
	}
	go a.prepareAddon(a.backgroundParent(), install, service, manifest)
	return nil
}

func (install addonInstall) manifest() (*addon.Manifest, error) {
	var manifest addon.Manifest
	if err := json.Unmarshal(install.ManifestJSON, &manifest); err != nil {
		return nil, err
	}
	return &manifest, nil
}

func addonEffectiveTools(install addonInstall, service mcpService, rows []mcpCatalogTool) ([]mcpCatalogTool, error) {
	manifest, err := install.manifest()
	if err != nil {
		return nil, err
	}
	prior := make(map[string]mcpCatalogTool, len(rows))
	for _, row := range rows {
		prior[row.Name] = row
	}
	out := slices.Clone(rows)
	var missing []string
	if len(install.MissingTools) > 0 {
		if err := json.Unmarshal(install.MissingTools, &missing); err != nil {
			return nil, err
		}
	}
	out = slices.DeleteFunc(out, func(row mcpCatalogTool) bool { return slices.Contains(missing, row.Name) })
	for _, name := range slices.Sorted(maps.Keys(manifest.Tools)) {
		tool := manifest.Tools[name]
		if _, exists := prior[name]; exists || slices.Contains(missing, name) || tool.Internal {
			continue
		}
		out = append(out, mcpCatalogTool{
			Name: name, ExposedName: service.Name + "_" + name,
			Title: addOnLabel(tool.Label), Description: addOnLabel(tool.Description),
			Access: "open", Risk: tool.Risk, ReadOnly: tool.Risk == "read",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		})
	}
	return out, nil
}

func addOnLabel(label addon.LocalText) string {
	if label.EN != "" {
		return label.EN
	}
	return label.ZH
}

func (a *App) addonInvocationState(ctx context.Context, install addonInstall) error {
	if install.Source != "third_party" {
		if _, err := a.addons.getRevocation(ctx, install.Name, install.Version); err == nil {
			return addonProblem{Code: "plugin_revoked"}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
		}
	}
	switch install.State {
	case "active":
		return nil
	case "revoked":
		return addonProblem{Code: "plugin_revoked"}
	case "disabled":
		return addonProblem{Code: "plugin_disabled"}
	default:
		return addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
}

type addonProblem struct {
	Code          string
	Field         string
	RetryAfterSec int
	InstallID     string
	ServiceID     string
	NeedCore      string
	Use           string
}

func (e addonProblem) Error() string { return e.Code }

func addonLoadProblem(err error) error {
	var occupied *addon.PrefixConflict
	switch {
	case errors.Is(err, errAddonStoreLoading):
		return addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	case errors.As(err, &occupied):
		return addonProblem{Code: "plugin_prefix_taken", InstallID: occupied.InstallID, ServiceID: occupied.ServiceID}
	default:
		return err
	}
}

func addonDownloadClient() *http.Client {
	out := newMCPOutbound(func(string) func(netip.Addr) bool {
		return func(ip netip.Addr) bool { return dialpolicy.AllowedUpstream(ip, false, nil) }
	}, nil, nil)
	client := out.client
	client.Timeout = 30 * time.Second
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !addonHTTPS(req.URL) || len(via) >= 10 {
			return errMCPUpstreamDenied
		}
		return nil
	}
	return client
}

func addonHTTPS(u *url.URL) bool {
	return u != nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Fragment == "" && u.Opaque == ""
}

func downloadAddon(ctx context.Context, client *http.Client, address string, limit int64) ([]byte, error) {
	u, err := url.Parse(address)
	if err != nil || !addonHTTPS(u) {
		return nil, errMCPUpstreamDenied
	}
	ctx = context.WithValue(ctx, mcpOutboundRouteKey{}, mcpOutboundRoute{scope: "user"})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errMCPUpstreamDenied
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errMCPUpstreamDenied
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errMCPUpstreamDenied
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errMCPUpstreamDenied
	}
	return data, nil
}

func addonTextFiles(data []byte) (pluginJSON, mcpJSON []byte, skill string, err error) {
	r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, nil, "", addonProblem{Code: "plugin_package_mismatch"}
	}
	seen := make(map[string]bool)
	for _, f := range r.File {
		name := f.Name
		isSkill := strings.HasPrefix(name, "skills/") && path.Base(name) == "SKILL.md" && strings.Count(name, "/") == 2
		if name != "plugin.json" && name != "mcp.json" && !isSkill {
			continue
		}
		if seen[name] || (isSkill && skill != "") || !f.Mode().IsRegular() || f.UncompressedSize64 > 1<<20 {
			return nil, nil, "", addonProblem{Code: "plugin_package_mismatch"}
		}
		seen[name] = true
		reader, err := f.Open()
		if err != nil {
			return nil, nil, "", addonProblem{Code: "plugin_package_mismatch"}
		}
		body, err := io.ReadAll(io.LimitReader(reader, (1<<20)+1))
		_ = reader.Close()
		if err != nil || len(body) > 1<<20 {
			return nil, nil, "", addonProblem{Code: "plugin_package_mismatch"}
		}
		switch name {
		case "plugin.json":
			pluginJSON = body
		case "mcp.json":
			mcpJSON = body
		default:
			skill = string(body)
		}
	}
	if len(pluginJSON) == 0 || len(mcpJSON) == 0 {
		return nil, nil, "", addonProblem{Code: "plugin_package_mismatch"}
	}
	return pluginJSON, mcpJSON, skill, nil
}

func (a *App) addonDownload() *http.Client {
	a.addons.mu.RLock()
	defer a.addons.mu.RUnlock()
	return a.addons.download
}

func (a *App) resolveAddonCandidate(ctx context.Context, input addonInstallInput) (addonCandidate, error) {
	if (input.Name == "") == (input.URL == "") || input.URL != "" && input.Version != "" {
		return addonCandidate{}, addonProblem{Code: "mcp_input_invalid", Field: "name"}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	client := a.addonDownload()
	candidate := addonCandidate{Origin: input.URL}
	if input.URL == "" {
		var err error
		candidate.Release, candidate.Origin, err = a.officialAddonRelease(ctx, client, input.Name, input.Version)
		if err != nil {
			return addonCandidate{}, err
		}
	} else {
		data, err := downloadAddon(ctx, client, input.URL, 1<<20)
		if err != nil {
			return addonCandidate{}, addonProblem{Code: "mcp_upstream_denied", Field: "url"}
		}
		if json.Unmarshal(data, &candidate.Release) != nil {
			return addonCandidate{}, addonProblem{Code: "mcp_input_invalid", Field: "url"}
		}
		candidate.Release.Source = "third_party"
	}
	release := candidate.Release
	if !addonDigest(release.ManifestSHA256) {
		return addonCandidate{}, addonProblem{Code: "plugin_package_mismatch"}
	}
	artifact, found := addonArtifactFor(release.Artifacts, "any")
	if !found && release.Source != "third_party" && len(release.Artifacts) > 0 {
		artifact, found = release.Artifacts[0], true
	}
	if !found || !addonDigest(artifact.SHA256) {
		return addonCandidate{}, addonProblem{Code: "plugin_package_mismatch"}
	}
	var data []byte
	var err error
	if release.Source == "third_party" {
		data, err = downloadAddon(ctx, client, artifact.URL, addonArchiveLimit)
	} else {
		data, err = a.readAddonArtifact(ctx, artifact)
	}
	if err != nil {
		return addonCandidate{}, err
	}
	if !addonMatchesDigest(data, artifact.SHA256) {
		return addonCandidate{}, addonProblem{Code: "plugin_package_mismatch"}
	}
	pluginJSON, mcpJSON, skill, err := addonTextFiles(data)
	if err != nil {
		return addonCandidate{}, err
	}
	if !addonMatchesDigest(pluginJSON, release.ManifestSHA256) {
		return addonCandidate{}, addonProblem{Code: "plugin_package_mismatch"}
	}
	manifest, err := addon.Parse(pluginJSON, mcpJSON)
	if err != nil {
		var inputErr *addon.InputError
		switch {
		case errors.Is(err, addon.ErrProtocolUnsupported):
			return addonCandidate{}, addonProblem{Code: "plugin_protocol_unsupported", NeedCore: release.MinCore}
		case errors.As(err, &inputErr):
			return addonCandidate{}, addonProblem{Code: "mcp_input_invalid", Field: inputErr.Field}
		default:
			return addonCandidate{}, err
		}
	}
	if manifest.Name != release.Name || manifest.Version != release.Version || manifest.Protocol != release.Protocol {
		return addonCandidate{}, addonProblem{Code: "plugin_package_mismatch"}
	}
	candidate.Manifest, candidate.Skill = manifest, skill
	return candidate, nil
}

func addonDigest(digest string) bool {
	if len(digest) != 64 {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

func addonMatchesDigest(data []byte, digest string) bool {
	sum := sha256.Sum256(data)
	return strings.EqualFold(hex.EncodeToString(sum[:]), digest)
}

func newerAddonVersion(next, current string) bool {
	cmp, err := release.Compare("v"+next, "v"+current)
	return err == nil && cmp > 0
}

func (a *App) readAddonArtifact(ctx context.Context, artifact addon.Artifact) ([]byte, error) {
	if !addonDigest(artifact.SHA256) {
		return nil, addonProblem{Code: "plugin_package_mismatch"}
	}
	if a.cfg.addonDir != "" {
		digest := strings.ToLower(artifact.SHA256) + ".zip"
		for _, name := range []string{digest, filepath.Join("preload", digest)} {
			file, err := os.Open(filepath.Join(a.cfg.addonDir, name))
			if err != nil {
				continue
			}
			data, err := io.ReadAll(io.LimitReader(file, addonArchiveLimit+1))
			_ = file.Close()
			if err == nil && len(data) <= addonArchiveLimit && addonMatchesDigest(data, artifact.SHA256) {
				return data, nil
			}
		}
	}
	origin, err := url.Parse(artifact.URL)
	if err != nil || !officialAddonOrigin(origin) {
		return nil, addonProblem{Code: "plugin_signature_invalid"}
	}
	client := *a.addonDownload()
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !officialAddonOrigin(req.URL) || len(via) >= 10 {
			return addonsig.ErrInvalid
		}
		return nil
	}
	data, err := downloadAddon(ctx, &client, artifact.URL, addonArchiveLimit)
	if err != nil {
		return nil, err
	}
	if !addonMatchesDigest(data, artifact.SHA256) {
		return nil, addonProblem{Code: "plugin_package_mismatch"}
	}
	return data, nil
}

func addonArtifactFor(artifacts []addon.Artifact, platform string) (addon.Artifact, bool) {
	for _, artifact := range artifacts {
		if artifact.Platform == platform {
			return artifact, true
		}
	}
	return addon.Artifact{}, false
}

func (a *App) officialAddonRelease(ctx context.Context, client *http.Client, name, version string) (addon.Release, string, error) {
	a.addons.mu.RLock()
	catalog := a.addons.catalog
	a.addons.mu.RUnlock()
	if catalog.index == nil {
		return addon.Release{}, "", addonProblem{Code: "plugin_unavailable", RetryAfterSec: 30}
	}
	var release addon.Release
	if version != "" {
		release, _ = catalog.index.Release(name, version)
	} else {
		for _, item := range catalog.index.Plugins {
			if item.Name == name && (release.Version == "" || newerAddonVersion(item.Version, release.Version)) {
				release = item
			}
		}
	}
	if release.Name == "" {
		return release, "", addonProblem{Code: "not_found"}
	}
	if _, revoked := catalog.index.Revoked(release.Name, release.Version); revoked {
		return addon.Release{}, "", addonProblem{Code: "plugin_revoked"}
	}
	origin, err := url.Parse(release.Artifacts[0].URL)
	if err != nil {
		return addon.Release{}, "", addonProblem{Code: "plugin_signature_invalid"}
	}
	origin.Path = path.Join(path.Dir(origin.Path), "release.json")
	origin.RawPath = ""
	signedClient := *client
	signedClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !addonHTTPS(req.URL) || !strings.EqualFold(req.URL.Hostname(), origin.Hostname()) ||
			(req.URL.Port() != "" && req.URL.Port() != "443") || len(via) >= 10 {
			return addonsig.ErrInvalid
		}
		return nil
	}
	data, err := downloadAddon(ctx, &signedClient, origin.String(), 1<<20)
	if err != nil {
		return addon.Release{}, "", addonProblem{Code: "plugin_signature_invalid"}
	}
	signature, err := downloadAddon(ctx, &signedClient, origin.String()+".sig", 4096)
	if err != nil || catalog.keys.VerifyEnvelope(data, signature) != nil {
		return addon.Release{}, "", addonProblem{Code: "plugin_signature_invalid"}
	}
	var signedRelease addon.Release
	if json.Unmarshal(data, &signedRelease) != nil || signedRelease.Name != release.Name ||
		signedRelease.Version != release.Version || signedRelease.ManifestSHA256 != release.ManifestSHA256 ||
		signedRelease.Protocol != release.Protocol || signedRelease.MinCore != release.MinCore ||
		signedRelease.Source != release.Source || !slices.Equal(signedRelease.Artifacts, release.Artifacts) {
		return addon.Release{}, "", addonProblem{Code: "plugin_signature_invalid"}
	}
	return release, a.cfg.addonIndexURL + "#" + release.Name, nil
}

func (a *App) addonCanClaim(m *addon.Manifest, source wire.PluginSource, scope wire.MCPSource, scopeID, except string, preserveName bool) error {
	if err := a.addons.ready(); err != nil {
		return addonLoadProblem(err)
	}
	names, available := a.addonCatalogNamesNow()
	if preserveName {
		names, available = nil, true
	}
	if source == "third_party" && !available {
		return addonProblem{Code: "plugin_unavailable", RetryAfterSec: 30}
	}
	return addonLoadProblem(a.addonPrefixFree(m, scope, scopeID, except, source, names))
}

func (a *App) getAddon(ctx context.Context, actor, id string, manage bool) (addonInstall, mcpService, *addon.Manifest, error) {
	if !a.opsEnabled() {
		return addonInstall{}, mcpService{}, nil, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	install, err := a.addons.getInstall(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return addonInstall{}, mcpService{}, nil, addonProblem{Code: "not_found"}
	}
	if err != nil {
		return addonInstall{}, mcpService{}, nil, err
	}
	service, err := a.addonService(ctx, id)
	if err != nil {
		return addonInstall{}, mcpService{}, nil, err
	}
	if manage {
		_, err = a.mcpAdminService(ctx, actor, service.ID)
	} else {
		_, err = a.mcpVisibleService(ctx, actor, service.ID)
	}
	if err != nil {
		return addonInstall{}, mcpService{}, nil, err
	}
	manifest, err := install.manifest()
	return install, service, manifest, err
}

func (a *App) setAddonState(ctx context.Context, actor, id, state string, runOn *wire.PluginRunOn) (wire.PluginView, error) {
	install, service, manifest, err := a.getAddon(ctx, actor, id, true)
	if err != nil {
		return wire.PluginView{}, err
	}
	if install.State == "revoked" {
		return wire.PluginView{}, addonProblem{Code: "plugin_revoked"}
	}
	prior := install
	move := runOn != nil && (runOn.Kind != install.RunKind || runOn.MachineID != install.RunMachineID.String)
	if move {
		options := addonRunOptions(addonCandidate{Manifest: manifest, Release: addon.Release{Source: string(install.Source)}})
		if state != "active" || !slices.Contains(options, runOn.Kind) || (runOn.Kind == "machine") != (runOn.MachineID != "") {
			return wire.PluginView{}, addonProblem{Code: "plugin_run_location_not_allowed"}
		}
		if err := a.authorizeAddonRunOn(actor, *runOn); err != nil {
			return wire.PluginView{}, err
		}
		install.RunKind, install.RunMachineID = runOn.Kind, mcpNullableString(runOn.MachineID)
	} else if runOn != nil && runOn.Kind == "machine" && runOn.MachineID == "" {
		return wire.PluginView{}, addonProblem{Code: "plugin_run_location_not_allowed"}
	}
	previous := install.UpdatedAtMS
	install.UpdatedAtMS = max(mcpNow(), previous+1)
	switch state {
	case "active":
		switch {
		case move, install.State == "disabled" && install.RunKind != "remote":
			install.State = "installing"
			install.PrepareID = mcpNullableString(newOpsID(time.Now())[3:])
			install.PendingVersion, install.PendingSinceMS = sql.NullString{}, sql.NullInt64{}
		case install.State == "active":
			return a.addonView(ctx, actor, install, service, manifest), nil
		case install.State == "disabled":
			install.State = state
		case install.State == "failed", install.State == "broken":
			if !addonRecoverable(install.Code.String) {
				return wire.PluginView{}, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
			}
			install.State = "installing"
			install.PrepareID = mcpNullableString(newOpsID(time.Now())[3:])
		default:
			return wire.PluginView{}, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
		}
	case "disabled":
		if install.State != "active" && install.State != "disabled" {
			return wire.PluginView{}, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
		}
		install.State = "disabled"
		install.PrepareID = sql.NullString{}
		install.PendingVersion, install.PendingSinceMS = sql.NullString{}, sql.NullInt64{}
	default:
		return wire.PluginView{}, addonProblem{Code: "mcp_input_invalid", Field: "state"}
	}
	install.Code = sql.NullString{}
	linked := "disabled"
	if install.State == "active" {
		linked = "enabled"
	}
	if err := a.addons.updateInstall(ctx, install, previous, func(tx *sql.Tx) error {
		return setAddonLinkedState(ctx, tx, service.ID, id, linked)
	}); err != nil {
		return wire.PluginView{}, err
	}
	if move || install.State == "disabled" {
		a.addons.pendingUpgrades.Delete(prior.PrepareID.String)
		a.stopAddon(prior, "", false)
		a.mcp.upstream.dropService(service.ID)
	}
	if install.State == "installing" {
		go a.prepareAddon(a.backgroundParent(), install, service, manifest)
	}
	a.notifyMCPChanged(ctx, []string{install.InstalledBy})
	return a.addonView(ctx, actor, install, service, manifest), nil
}

func addonRecoverable(code string) bool {
	switch code {
	case "prepare_timeout", "package_missing", "machine_outdated", "machine_offline", "runner_unavailable":
		return true
	default:
		return false
	}
}

func (a *App) stopAddon(install addonInstall, version string, remove bool) {
	if install.RunKind == "cloud" {
		if client := a.addonRunner.Load(); client != nil {
			ctx, cancel := context.WithTimeout(a.backgroundParent(), 10*time.Second)
			defer cancel()
			_, _ = client.post(ctx, "/v1/stop", wire.AddonStop{InstallID: install.ID, Version: version, Remove: remove}, nil)
		}
		return
	}
	if install.RunKind != "machine" || a.hub == nil {
		return
	}
	conn, online := a.hub.DaemonConn(install.RunMachineID.String)
	if !online || conn.addonHost == nil {
		return
	}
	frame, err := wire.NewFrame(wire.TypeAddonStop, wire.AddonStop{InstallID: install.ID, Version: version, Remove: remove})
	if err == nil {
		a.hub.sendToDaemonConn(conn, frame)
	}
}

func (a *App) uninstallAddon(ctx context.Context, actor, id, via string) error {
	install, service, _, err := a.getAddon(ctx, actor, id, true)
	if err != nil {
		return err
	}
	var calls []opsCall
	err = a.addons.deleteInstall(ctx, install, func(tx *sql.Tx) error {
		if err := lockAddonService(ctx, tx, service.ID, install.ID); err != nil {
			return err
		}
		var err error
		calls, err = withdrawOpsDecisionsInTx(ctx, tx, service.ID, actor, via)
		if err != nil {
			return err
		}
		return deleteAddonService(ctx, tx, service.ID, id)
	})
	if err != nil {
		return err
	}
	a.addons.pendingUpgrades.Delete(install.PrepareID.String)
	a.stopAddon(install, "", true)
	a.mcp.upstream.dropService(service.ID)
	after := context.WithoutCancel(ctx)
	for _, call := range calls {
		a.logOpsCallToAction(after, call)
		a.emitOpsSettlement(after, call.ID)
	}
	if vault, ok := a.mcpCredentialVault().(ext.OpsVaultBinding); ok {
		unbindCtx, cancel := context.WithTimeout(after, 10*time.Second)
		defer cancel()
		if err := vault.UnbindOps(unbindCtx, actor, service.ID, service.Auth.ServerKey); err != nil {
			a.log.Warn("unable to unlink a plugin credential", zap.String("serviceId", service.ID))
		}
	}
	a.notifyMCPChanged(after, []string{install.InstalledBy})
	return nil
}

func (a *App) sweepAddonRevocations(ctx context.Context) {
	if a.addons.db == nil {
		return
	}
	installs, err := a.addons.listRevoked(ctx)
	if err != nil {
		a.log.Warn("unable to apply plugin revocations", zap.Error(err))
		return
	}
	for _, install := range installs {
		service, err := a.addonService(ctx, install.ID)
		if err != nil {
			continue
		}
		previous := install.UpdatedAtMS
		install.State, install.Code, install.UpdatedAtMS = "revoked", mcpNullableString("plugin_revoked"), mcpNow()
		install.PendingVersion, install.PendingSinceMS, install.PrepareID = sql.NullString{}, sql.NullInt64{}, sql.NullString{}
		if err := a.addons.updateInstall(ctx, install, previous, func(tx *sql.Tx) error {
			return setAddonLinkedState(ctx, tx, service.ID, install.ID, "disabled")
		}); err == nil {
			a.stopAddon(install, "", false)
			a.mcp.upstream.dropService(service.ID)
			a.notifyMCPChanged(ctx, []string{install.InstalledBy})
		}
	}
}

func (a *App) addonUpdateCandidate(ctx context.Context, install addonInstall, old *addon.Manifest, version string) (addonCandidate, addon.PluginDiff, error) {
	input := addonInstallInput{Name: install.Name, Version: version}
	if install.Source == "third_party" {
		input = addonInstallInput{URL: install.Origin}
	}
	candidate, err := a.resolveAddonCandidate(ctx, input)
	if err != nil {
		return addonCandidate{}, addon.PluginDiff{}, err
	}
	unchanged := candidate.Manifest.Name == old.Name && candidate.Manifest.ToolPrefix == old.ToolPrefix
	if err := a.addonCanClaim(candidate.Manifest, install.Source, install.Scope, install.ScopeID, install.ID, unchanged); err != nil {
		return addonCandidate{}, addon.PluginDiff{}, err
	}
	if candidate.Manifest.Name != install.Name || candidate.Release.Source != string(install.Source) ||
		version != "" && version != candidate.Manifest.Version {
		return addonCandidate{}, addon.PluginDiff{}, addonProblem{Code: "plugin_preview_stale"}
	}
	diff := addon.Diff(old, candidate.Manifest)
	if old.ToolPrefix != candidate.Manifest.ToolPrefix {
		diff.Changed = append(diff.Changed, wire.PluginRiskChange{Tool: old.ToolPrefix, Field: "toolPrefix", From: old.ToolPrefix, To: candidate.Manifest.ToolPrefix})
	}
	return candidate, diff, nil
}

func (a *App) checkAddonUpdate(ctx context.Context, actor, id string) (wire.PluginView, error) {
	install, service, manifest, err := a.getAddon(ctx, actor, id, true)
	if err != nil {
		return wire.PluginView{}, err
	}
	if install.Source != "third_party" {
		return wire.PluginView{}, addonProblem{Code: "plugin_kind_unsupported"}
	}
	candidate, diff, err := a.addonUpdateCandidate(ctx, install, manifest, "")
	if err != nil {
		return wire.PluginView{}, err
	}
	if newerAddonVersion(candidate.Manifest.Version, install.Version) {
		install.AvailableVersion = mcpNullableString(candidate.Manifest.Version)
		install.AvailableDiff, _ = json.Marshal(diff.Wire())
	} else {
		install.AvailableVersion, install.AvailableDiff = sql.NullString{}, nil
	}
	if err := a.addons.updateInstall(ctx, install, install.UpdatedAtMS, nil); err != nil {
		return wire.PluginView{}, err
	}
	return a.addonView(ctx, actor, install, service, manifest), nil
}

func (a *App) upgradeAddon(ctx context.Context, actor, id, version, previewHash string, confirmed bool) (wire.PluginInstallResult, error) {
	install, service, manifest, err := a.getAddon(ctx, actor, id, true)
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	candidate, diff, err := a.addonUpdateCandidate(ctx, install, manifest, version)
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	if !newerAddonVersion(candidate.Manifest.Version, install.Version) || install.PendingVersion.Valid {
		return wire.PluginInstallResult{}, addonProblem{Code: "plugin_preview_stale"}
	}
	frozen := candidate.preview(addonInstallInput{}).PreviewHash
	if !confirmed && (diff.Widens() || install.Source == "third_party") || previewHash != "" && previewHash != frozen {
		return wire.PluginInstallResult{}, addonProblem{Code: "plugin_preview_stale"}
	}
	if !slices.Contains(addonRunOptions(candidate), install.RunKind) {
		return wire.PluginInstallResult{}, addonProblem{Code: "plugin_run_location_not_allowed"}
	}
	previous := install.UpdatedAtMS
	now := time.Now().UTC()
	install.UpdatedAtMS = max(now.UnixMilli(), previous+1)
	install.PendingVersion = mcpNullableString(candidate.Manifest.Version)
	install.PendingSinceMS = sql.NullInt64{Int64: now.UnixMilli(), Valid: true}
	install.PrepareID = mcpNullableString(newOpsID(now)[3:])
	if err := a.addons.updateInstall(ctx, install, previous, nil); err != nil {
		return wire.PluginInstallResult{}, err
	}
	go a.prepareAddonUpgrade(a.backgroundParent(), install, service, candidate)
	view := a.addonView(ctx, actor, install, service, manifest)
	return wire.PluginInstallResult{Status: "upgraded", Plugin: &view}, nil
}

func (a *App) prepareAddonUpgrade(parent context.Context, previous addonInstall, service mcpService, candidate addonCandidate) {
	ctx, cancel := context.WithTimeout(parent, time.Minute)
	defer cancel()
	next := addonUpgradeInstall(previous, candidate)
	if previous.RunKind == "machine" {
		a.addons.pendingUpgrades.Store(previous.PrepareID.String, candidate)
		if err := a.sendMachineAddonPrepare(next); err != nil {
			a.addons.pendingUpgrades.Delete(previous.PrepareID.String)
			a.failAddonPrepare(ctx, previous, next.Version, opsFailureCode(err))
		}
		return
	}
	var local map[string]json.RawMessage
	if previous.RunKind == "cloud" {
		var err error
		local, err = a.prepareRunnerAddon(ctx, next)
		if err != nil {
			a.failAddonPrepare(ctx, previous, next.Version, opsFailureCode(err))
			return
		}
	}
	a.finishAddonUpgrade(ctx, previous, service, candidate, local)
}

func addonUpgradeInstall(previous addonInstall, candidate addonCandidate) addonInstall {
	next := previous
	next.Version = candidate.Manifest.Version
	next.ToolPrefix = candidate.Manifest.ToolPrefix
	next.ManifestSHA256 = candidate.Release.ManifestSHA256
	next.ManifestJSON, _ = json.Marshal(candidate.Manifest)
	next.ArtifactsJSON, _ = json.Marshal(candidate.Release.Artifacts)
	return next
}

func (a *App) finishAddonUpgrade(ctx context.Context, previous addonInstall, service mcpService, candidate addonCandidate, local map[string]json.RawMessage) {
	next := addonUpgradeInstall(previous, candidate)
	service = addonServiceOf(service, next, candidate.Manifest)
	catalog, err := a.collectAddonTools(ctx, next, service, candidate.Manifest, local)
	if err != nil {
		a.failAddonPrepare(ctx, previous, next.Version, opsFailureCode(err))
		return
	}
	next.UpdatedAtMS = mcpNow()
	next.PendingVersion, next.PendingSinceMS, next.PrepareID = sql.NullString{}, sql.NullInt64{}, sql.NullString{}
	next.AvailableVersion, next.AvailableDiff = sql.NullString{}, nil
	next.State, next.Code = "active", sql.NullString{}
	if previous.State == "disabled" {
		next.State = "disabled"
	}
	next.storeToolCatalog(candidate.Manifest, catalog)
	prior, err := a.mcp.store.listTools(ctx, service.ID)
	if err != nil {
		a.failAddonPrepare(ctx, previous, next.Version, opsFailureCode(err))
		return
	}
	prefixChanged := previous.ToolPrefix != next.ToolPrefix
	tools := catalog.tools
	for i := range tools {
		for _, row := range prior {
			if row.Name == tools[i].Name {
				tools[i].Access, tools[i].WriteMode = row.Access, row.WriteMode
				if !prefixChanged {
					tools[i].ExposedName = row.ExposedName
				}
				break
			}
		}
	}
	newKey := addonPrefixKey{scope: next.Scope, scopeID: next.ScopeID, prefix: next.ToolPrefix}
	if prefixChanged {
		err := a.addonCanClaim(candidate.Manifest, next.Source, next.Scope, next.ScopeID, next.ID, false)
		if err == nil {
			err = a.addons.claim(newKey, addon.PrefixConflict{InstallID: next.ID, ServiceID: service.ID})
		}
		if err != nil {
			a.failAddonPrepare(ctx, previous, next.Version, opsFailureCode(addonLoadProblem(err)))
			return
		}
	}
	err = a.addons.updateInstall(ctx, next, previous.UpdatedAtMS, func(tx *sql.Tx) error {
		state := "enabled"
		if next.State == "disabled" {
			state = "disabled"
		}
		if err := updateAddonServiceManifest(ctx, tx, service); err != nil {
			return err
		}
		if err := replaceAddonSkill(ctx, tx, next, service, candidate, state); err != nil {
			return err
		}
		return replaceAddonCatalog(ctx, tx, service.ID, next.ID, state, tools)
	})
	if err != nil {
		if prefixChanged {
			a.addons.release(newKey, next.ID)
		}
		code := opsFailureCode(err)
		if mcpDuplicate(err) {
			code = "plugin_prefix_taken"
		}
		a.failAddonPrepare(ctx, previous, next.Version, code)
		return
	}
	a.addons.pendingUpgrades.Delete(previous.PrepareID.String)
	if prefixChanged {
		a.addons.release(addonPrefixKey{scope: previous.Scope, scopeID: previous.ScopeID, prefix: previous.ToolPrefix}, previous.ID)
	}
	a.mcp.upstream.dropService(service.ID)
	a.notifyMCPChanged(ctx, []string{next.InstalledBy})
	parent := a.backgroundParent()
	a.addonInvokes.waitForVersion(parent, previous.ID, previous.Version)
	a.stopAddon(previous, previous.Version, false)
}

func addonServiceID(actor, key string) string {
	return "mcp_" + uuid.NewSHA1(uuid.NameSpaceURL, []byte(opsDigest([]byte(actor), []byte(key)))).String()
}

func (a *App) sweepAddonPreparations(ctx context.Context, now time.Time) {
	if a.addons.db == nil {
		return
	}
	cutoff := now.Add(-10 * time.Minute).UnixMilli()
	installs, err := a.addons.listTimedOut(ctx, cutoff)
	if err != nil {
		a.log.Warn("unable to check pending plugin preparations", zap.Error(err))
		return
	}
	for _, install := range installs {
		previous := install.UpdatedAtMS
		install.UpdatedAtMS = now.UnixMilli()
		version := install.Version
		prepareID := install.PrepareID.String
		if install.PendingSinceMS.Valid && install.PendingSinceMS.Int64 <= cutoff {
			version = install.PendingVersion.String
			install.PendingVersion = sql.NullString{}
			install.PendingSinceMS = sql.NullInt64{}
			install.Code = mcpNullableString("upgrade_timeout")
		} else {
			install.State = "failed"
			install.Code = mcpNullableString("prepare_timeout")
		}
		install.PrepareID = sql.NullString{}
		if err := a.addons.updateInstall(ctx, install, previous, nil); err == nil {
			a.addons.pendingUpgrades.Delete(prepareID)
			a.stopAddon(install, version, false)
			a.notifyMCPChanged(ctx, []string{install.InstalledBy})
		}
	}
	if !a.opsEnabled() {
		return
	}
	bound, err := a.addons.listBoundRemoteAddons(ctx)
	if err != nil {
		a.log.Warn("unable to check bindings for waiting plugins", zap.Error(err))
		return
	}
	for _, install := range bound {
		service, err := a.addonService(ctx, install.ID)
		if err == nil {
			err = a.queueBoundRemoteAddon(ctx, install, service)
		}
		if err != nil {
			a.log.Warn("unable to prepare the bound plugin", zap.String("install", install.ID), zap.Error(err))
		}
	}
}

func (a *App) retryRecoverableAddons(ctx context.Context) {
	if a.addons.db == nil || !a.opsEnabled() {
		return
	}
	runner := a.addonRunner.Load()
	if runner == nil {
		a.startAddonRunner(a.backgroundParent())
		return
	}
	health, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(health, http.MethodGet, runner.url+"/healthz", nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+runner.token)
	res, err := runner.http.Do(req)
	if err != nil {
		return
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		return
	}
	installs, err := a.addons.listRunnerRecovery(ctx)
	if err != nil {
		return
	}
	for _, install := range installs {
		_, _ = a.setAddonState(ctx, install.InstalledBy, install.ID, "active", nil)
	}
}

// addonCatalogNames contains names and prefixes reserved by the official directory.
type addonCatalogNames map[string]struct{}

func (a *App) addonPrefixFree(m *addon.Manifest, scope wire.MCPSource, scopeID, exceptID string, source wire.PluginSource, catalogNames addonCatalogNames) error {
	if err := a.addons.ready(); err != nil {
		return err
	}
	if source != "official" && source != "builtin" &&
		(daemonext.IsHubProductName(m.ToolPrefix) || daemonext.IsHubProductName(m.Name)) {
		return &addon.PrefixConflict{}
	}
	if source == "third_party" {
		_, nameReserved := catalogNames[m.Name]
		_, prefixReserved := catalogNames[m.ToolPrefix]
		if nameReserved || prefixReserved {
			return &addon.PrefixConflict{}
		}
	}
	registered := a.descriptionNames()
	return addon.CheckPrefix(m, func(name string) bool {
		return slices.Contains(registered, name)
	}, func(prefix string) *addon.PrefixConflict {
		return a.addons.prefixConflict(scope, scopeID, prefix, exceptID)
	})
}
