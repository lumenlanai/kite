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
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/addonsig"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/addonhost"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/lib/release"
	"github.com/lumenlanai/kite/wire"
)

const addonArchiveLimit = addon.ArchiveLimit

type addonInstallInput struct {
	Name           string           `json:"name,omitempty"`
	Version        string           `json:"version,omitempty"`
	URL            string           `json:"url,omitempty"`
	Path           string           `json:"path,omitempty"`
	MachineID      string           `json:"machineId,omitempty"`
	InspectID      string           `json:"inspectId,omitempty"`
	PreviewHash    string           `json:"previewHash,omitempty"`
	RunOn          wire.PluginRunOn `json:"runOn"`
	Policy         wire.OpsPolicy   `json:"policy"`
	Scope          wire.MCPSource   `json:"scope"`
	ScopeID        string           `json:"scopeId,omitempty"`
	CredentialID   string           `json:"credentialId,omitempty"`
	ConnectMethod  string           `json:"connectMethod,omitempty"`
	IdempotencyKey string           `json:"idempotencyKey,omitempty"`
	Reason         string           `json:"reason,omitempty"`
	// WithDependencies also brings up what the app depends on; unset means yes.
	WithDependencies *bool `json:"withDependencies,omitempty"`
	defaultInstall   bool
	actor            string
	// serviceID is the service id allotted when a confirmation card opened,
	// from the requester and idempotency key; empty derives it from the caller.
	serviceID string
	// serverKey is the cloud server target of an official plugin that creates
	// servers, set by the connection entry of the cloud edition.
	serverKey *ext.OpsServerKey
	// choices are the app permissions the person picked in the web install
	// dialog. Unexported: an agent's arguments and a frozen card cannot hold it.
	choices map[string]string
	// machines are the targets of a file handler, resolved at install time.
	machines []string
}

type addonCandidate struct {
	Release    addon.Release
	Origin     string
	Manifest   *addon.Manifest
	Skill      string
	Icon       *addon.Icon
	Views      []appViewRecord
	ViewBodies map[string][]byte
}

func (c addonCandidate) appViewsJSON() json.RawMessage {
	if len(c.Views) == 0 {
		return nil
	}
	raw, _ := json.Marshal(c.Views)
	return raw
}

var addonToolName = regexp.MustCompile(`^[a-z][a-z0-9_]{1,40}$`)

func addonRunOptions(candidate addonCandidate) []string {
	for _, server := range candidate.Manifest.Servers {
		if server.Command != "" {
			switch candidate.Release.Source {
			case "builtin":
				// Built-in plugins run only as remote services (A9).
				return []string{}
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
	scope, scopeID, err := a.mcpManageScope(ctx, actor, input.Scope, input.ScopeID)
	if err != nil {
		return wire.PluginInstallPreview{}, err
	}
	if err := a.addons.ready(); err != nil {
		return wire.PluginInstallPreview{}, addonLoadProblem(err)
	}
	input.Scope, input.ScopeID = scope, scopeID
	input.actor = actor
	candidate, err := a.resolveAddonCandidate(ctx, input)
	if err != nil {
		return wire.PluginInstallPreview{}, err
	}
	source := wire.PluginSource(candidate.Release.Source)
	if err := a.addonCanClaim(candidate.Manifest, source, scope, scopeID, "", false); err != nil {
		return wire.PluginInstallPreview{}, err
	}
	a.cacheAddonIcon(ctx, candidate)
	out := candidate.preview(input)
	a.describePreviewConnect(ctx, actor, input, candidate, &out.Permissions)
	err = a.describeDependencies(ctx, actor, scope, candidate.Manifest, &out)
	return out, err
}

func (c addonCandidate) preview(input addonInstallInput) wire.PluginInstallPreview {
	manifest := c.Manifest
	listing := wire.PluginListing{
		Name: manifest.Name, DisplayName: wire.LocalText(manifest.DisplayName), Description: manifest.Blurb(),
		Category: manifest.Category, Version: manifest.Version, Source: wire.PluginSource(c.Release.Source),
		App: manifest.App != nil,
	}
	if manifest.App != nil {
		for _, handler := range manifest.App.FileHandlers {
			listing.FileExtensions = append(listing.FileExtensions, handler.Extensions...)
		}
		// A directory that annotates an app release can fill what an older manifest cannot say.
		if len(listing.FileExtensions) == 0 {
			listing.FileExtensions = append(listing.FileExtensions, c.Release.FileExtensions...)
		}
	}
	if len(listing.FileExtensions) > 0 {
		slices.Sort(listing.FileExtensions)
		listing.FileExtensions = slices.Compact(listing.FileExtensions)
	}
	if manifest.Notify != nil {
		listing.NotifyEvents = slices.Clone(manifest.Notify.Events)
	} else if len(c.Release.NotifyEvents) > 0 {
		listing.NotifyEvents = slices.Clone(c.Release.NotifyEvents)
	}
	if manifest.Icon != nil {
		listing.IconSHA256 = manifest.Icon.SHA256
	}
	for _, dep := range manifest.Dependencies {
		listing.Dependencies = append(listing.Dependencies, wire.PluginDependencyRef{
			Plugin: dep.Plugin, Name: wire.LocalText{ZH: dep.Plugin, EN: dep.Plugin}, Optional: dep.Optional,
		})
	}
	locator, _ := json.Marshal(addonInstallInput{
		Name: input.Name, Version: input.Version, URL: input.URL, Path: input.Path, MachineID: input.MachineID,
	})
	frozen, _ := json.Marshal(c.Release)
	contents, _ := json.Marshal(c.Manifest)
	permissions := manifest.Permissions(addonRunOptions(c))
	permissions.MultiMachine = addonMultiCapable(manifest)
	permissions.App = appPermissionViews(manifest, nil)
	return wire.PluginInstallPreview{
		InspectID: base64.RawURLEncoding.EncodeToString(locator), Listing: listing,
		Permissions: permissions, Signed: c.Release.Source != "third_party",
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
		input.Path, input.MachineID = request.Path, request.MachineID
	}
	input.actor = actor
	candidate, err := a.resolveAddonCandidate(ctx, input)
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	if candidate.preview(input).PreviewHash != input.PreviewHash {
		return wire.PluginInstallResult{}, addonProblem{Code: "plugin_preview_stale"}
	}
	source := wire.PluginSource(candidate.Release.Source)
	if source != "third_party" {
		revoked, err := a.addonReleaseRevoked(ctx, candidate.Manifest.Name, candidate.Manifest.Version)
		if err != nil {
			return wire.PluginInstallResult{}, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
		}
		if revoked {
			return wire.PluginInstallResult{}, addonProblem{Code: "plugin_revoked"}
		}
	}
	if policy := installedProvider[ext.AddonPolicy](a.plugins, personalAddonPolicy{}); source == "third_party" &&
		!policy.ThirdPartyAllowed(ctx, scope, scopeID, actor) {
		return wire.PluginInstallResult{}, addonProblem{Code: "plugin_run_location_not_allowed"}
	}
	if err := checkAppChoices(candidate.Manifest, input.choices); err != nil {
		return wire.PluginInstallResult{}, err
	}
	runOn := input.RunOn
	options := addonRunOptions(candidate)
	localMachine := addonLocalMachine(candidate.Origin)
	if localMachine != "" && slices.Contains(options, "machine") {
		if runOn.Kind == "" || runOn.Kind == "machine" && runOn.MachineID == "" {
			runOn = wire.PluginRunOn{Kind: "machine", MachineID: input.MachineID}
		}
		if runOn.Kind != "machine" || runOn.MachineID != input.MachineID {
			return wire.PluginInstallResult{}, addonProblem{Code: "plugin_run_location_not_allowed"}
		}
	}
	if runOn.Kind == "" && len(options) == 1 && options[0] == "remote" {
		runOn.Kind = "remote"
	}
	if runOn.Kind == "machine" && slices.Contains(options, "machine") {
		machines, err := a.addonRunMachines(actor, runOn, candidate.Manifest, source, scope, candidate.Origin)
		if err != nil {
			return wire.PluginInstallResult{}, err
		}
		runOn.MachineID = machines[0]
		if addonMultiCapable(candidate.Manifest) {
			input.machines = machines
		}
	}
	if !slices.Contains(options, runOn.Kind) || (runOn.Kind == "machine") != (runOn.MachineID != "") {
		return wire.PluginInstallResult{}, addonProblem{Code: "plugin_run_location_not_allowed"}
	}
	if err := a.authorizeAddonRunOn(actor, runOn); err != nil {
		return wire.PluginInstallResult{}, err
	}
	suggestion, err := a.addonCredentialSuggestion(ctx, actor, scope, candidate, input.ConnectMethod, input.CredentialID)
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	if len(candidate.Manifest.Dependencies) > 0 {
		// Nothing is installed for an app that could not be installed itself.
		if err := a.addonCanInstall(ctx, candidate.Manifest, source, scope, scopeID); err != nil {
			return wire.PluginInstallResult{}, err
		}
	}
	input.Scope, input.ScopeID = scope, scopeID
	steps, stopped, err := a.installDependencies(ctx, who, input, candidate.Manifest, runOn)
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	if stopped {
		return incompleteInstall(steps, candidate.Manifest.Name, "pending", ""), nil
	}
	result, err := a.installCandidate(ctx, who, input, candidate, runOn, suggestion)
	switch {
	case steps == nil:
		return result, err
	case err != nil:
		return incompleteInstall(steps, candidate.Manifest.Name, "failed", mcpFailureCode(err)), nil
	}
	status := "done"
	if result.Status == "already_installed" {
		status = "skipped"
	}
	result.Steps = append(steps, wire.PluginStep{Plugin: candidate.Manifest.Name, Status: status})
	return result, nil
}

// installCandidate installs one checked package, in one transaction.
func (a *App) installCandidate(ctx context.Context, who mcpCaller, input addonInstallInput, candidate addonCandidate,
	runOn wire.PluginRunOn, suggestion *wire.OpsCredentialRef) (wire.PluginInstallResult, error) {
	actor, scope, scopeID := who.member, input.Scope, input.ScopeID
	source := wire.PluginSource(candidate.Release.Source)
	serviceID := input.serviceID
	if serviceID == "" {
		serviceID = addonServiceID(actor, input.IdempotencyKey)
	}
	existing, err := a.addonInstallNamed(ctx, scope, scopeID, candidate.Manifest.Name)
	if err == nil {
		return a.existingAddonResult(ctx, who, existing, candidate, suggestion, input.ConnectMethod)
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
		CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(), AppViewsJSON: candidate.appViewsJSON(),
		PrepareID: mcpNullableString(newOpsID(now)[3:]), RunAllMachines: runOn.Kind == "machine" && runOn.AllMachines,
	}
	if install.multiTarget() {
		install.PrepareID = sql.NullString{}
	}
	service := mcpService{
		ID: serviceID, AddonInstallID: id, Name: install.ToolPrefix, DisplayName: addOnLabel(candidate.Manifest.DisplayName),
		Scope: scope, ScopeID: scopeID, State: "disabled", AuthKind: "none", Policy: policy,
		CreatedBy: actor, CreatedAt: install.CreatedAtMS, UpdatedAt: install.UpdatedAtMS,
	}
	service = addonServiceOf(service, install, candidate.Manifest)
	service.Auth.ServerKey = input.serverKey
	// A plugin with a remote service waits for the account; one that also runs
	// locally prepares and then stops at the remote for the same reason.
	waitingForBinding := install.RunKind == "remote" && needsBoundRemote(candidate.Manifest)
	if waitingForBinding {
		install.PrepareID = sql.NullString{}
		install.Code = mcpNullableString("mcp_binding_required")
	}
	key := addonPrefixKey{scope: scope, scopeID: scopeID, prefix: install.ToolPrefix}
	if err := a.addons.claim(key, addon.PrefixConflict{InstallID: id, ServiceID: serviceID}); err != nil {
		return wire.PluginInstallResult{}, addonLoadProblem(err)
	}
	return a.commitAddonInstall(ctx, who, install, service, candidate, suggestion, input)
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
	if manifest.TakesConnection() {
		service.AuthKind = "token"
		if creds := manifest.CredentialSpec(""); creds != nil && creds.Header != nil {
			service.Auth.TokenHeader, service.Auth.TokenPrefix = creds.Header.Name, creds.Header.Prefix
		}
	}
	return service
}

func (a *App) commitAddonInstall(ctx context.Context, who mcpCaller, install addonInstall, service mcpService, candidate addonCandidate,
	suggestion *wire.OpsCredentialRef, input addonInstallInput) (wire.PluginInstallResult, error) {
	a.cacheAddonIcon(ctx, candidate)
	err := a.addons.insertInstall(ctx, install, func(tx *sql.Tx) (string, error) {
		if err := storeAddonViews(ctx, tx, install, candidate, install.CreatedAtMS); err != nil {
			return "", err
		}
		if err := insertMCPService(ctx, tx, service, nil); err != nil {
			return "", err
		}
		for _, machine := range input.machines {
			if err := saveAddonTarget(ctx, tx, newAddonTarget(install, machine)); err != nil {
				return "", err
			}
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
		if err := insertAppGrants(ctx, tx, who.member, install, input.choices); err != nil {
			return "", err
		}
		if input.defaultInstall {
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
				return a.existingAddonResult(ctx, who, existing, candidate, suggestion, input.ConnectMethod)
			}
			conflictingService := a.mcp.store.serviceScopeNameID(ctx, install.Scope, install.ScopeID, install.ToolPrefix)
			return wire.PluginInstallResult{}, addonProblem{Code: "plugin_prefix_taken", ServiceID: conflictingService}
		}
		return wire.PluginInstallResult{}, err
	}
	a.auditAppPermissions(who.member, install, input.choices)
	view := a.addonView(ctx, who.member, install, service, candidate.Manifest)
	if machine := addonLocalMachine(install.Origin); machine != "" {
		a.syncAddonLocalKeepForMachine(a.backgroundParent(), machine)
	}
	result := wire.PluginInstallResult{Status: "installed", Plugin: &view,
		Permissions: a.appPermissionAsk(ctx, who, install, candidate.Manifest)}
	// What runs locally is prepared without waiting for the account.
	if install.PrepareID.Valid || install.multiTarget() {
		go a.prepareAddon(a.backgroundParent(), install, service, candidate.Manifest)
	}
	if candidate.Manifest.TakesConnection() {
		var connected bool
		if result.ConnectCard, connected = a.connectAfterInstall(ctx, who, install, service, suggestion, input.ConnectMethod); connected {
			view = a.addonView(ctx, who.member, install, service, candidate.Manifest)
		}
	}
	return result, nil
}

func (a *App) addonCredentialSuggestion(ctx context.Context, actor string, scope wire.MCPSource, candidate addonCandidate, method, id string) (*wire.OpsCredentialRef, error) {
	if method != "" && !slices.ContainsFunc(candidate.Manifest.ConnectMethods(), func(m addon.ConnectMethod) bool { return m.ID == method }) {
		return nil, mcpFailure("connect_method_unavailable", "connectMethod")
	}
	// 没装密钥保管应用时，凭据编号认的是本人保险箱里的条目。
	if id != "" && a.opsCredentialChooser() == nil && a.mcpCredentialVault() == nil && candidate.Manifest.TakesConnection() {
		return a.savedKeySuggestion(ctx, actor, candidate.Manifest, method, id)
	}
	if id == "" {
		return nil, nil
	}
	creds := candidate.Manifest.CredentialSpec("")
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

func (a *App) existingAddonResult(ctx context.Context, who mcpCaller, install addonInstall, candidate addonCandidate, suggestion *wire.OpsCredentialRef, method string) (wire.PluginInstallResult, error) {
	result, service, manifest, err := a.alreadyInstalled(ctx, who, install, candidate)
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	if result.Plugin.CredentialState == "needs_binding" && (install.State == "installing" || install.State == "active") {
		var connected bool
		if result.ConnectCard, connected = a.connectAfterInstall(ctx, who, install, service, suggestion, method); connected {
			*result.Plugin = a.addonView(ctx, who.member, install, service, manifest)
		}
	}
	return result, nil
}

// alreadyInstalled answers a request for a package that is installed here; a
// different package under the same name is refused. It connects nothing.
func (a *App) alreadyInstalled(ctx context.Context, who mcpCaller, install addonInstall, candidate addonCandidate) (wire.PluginInstallResult, mcpService, *addon.Manifest, error) {
	var none wire.PluginInstallResult
	service, err := a.addonService(ctx, install.ID)
	if err != nil {
		return none, service, nil, err
	}
	if install.Source != wire.PluginSource(candidate.Release.Source) || install.Origin != candidate.Origin {
		return none, service, nil, addonProblem{Code: "plugin_prefix_taken", InstallID: install.ID, ServiceID: service.ID}
	}
	manifest, err := install.manifest()
	if err != nil {
		return none, service, nil, err
	}
	view := a.addonView(ctx, who.member, install, service, manifest)
	return wire.PluginInstallResult{Status: "already_installed", Plugin: &view,
		Permissions: a.appPermissionAsk(ctx, who, install, manifest)}, service, manifest, nil
}

func (a *App) addonView(ctx context.Context, actor string, install addonInstall, service mcpService, manifest *addon.Manifest) wire.PluginView {
	view := wire.PluginView{
		InstallID: install.ID, Kind: "package", Name: install.Name, ToolPrefix: install.ToolPrefix,
		DisplayName: wire.LocalText(manifest.DisplayName), Description: manifest.Blurb(),
		Category: manifest.Category, Version: install.Version, Source: install.Source, Scope: install.Scope,
		State: install.State, Code: install.Code.String, RunOn: wire.PluginRunOn{Kind: install.RunKind, MachineID: install.RunMachineID.String},
		FromMachineID: addonLocalMachine(install.Origin),
		ServiceID:     service.ID, CredentialState: "none", Policy: &service.Policy, AvailableVersion: install.AvailableVersion.String, Upgrading: install.PendingVersion.Valid,
		Permissions: manifest.Permissions(addonRunOptions(addonCandidate{Manifest: manifest, Release: addon.Release{Source: string(install.Source)}})),
		Cards:       make([]wire.PluginCard, 0, len(manifest.Cards)),
		Editable:    a.mcpScopePolicy().MCPAdmin(ctx, actor, ext.MCPScopeKind(install.Scope), install.ScopeID),
	}
	view.Permissions.MultiMachine = addonMultiCapable(manifest) && install.Scope == "user"
	if install.PendingVersion.Valid && install.awaitsAccount() {
		view.Code = "" // an update is under way; the code is back if it fails
	}
	if manifest.Icon != nil {
		view.IconSHA256 = manifest.Icon.SHA256
	}
	view.CreatedAtMS = install.CreatedAtMS
	if install.RunMachineID.String != "" {
		view.RunOn.MachineName = a.machineDisplayName(install.RunMachineID.String)
	}
	if install.multiTarget() {
		view.RunOn.AllMachines = install.RunAllMachines
		targets, err := a.addonTargets(ctx, install.ID)
		if err != nil {
			a.log.Warn("unable to list the computers of a plugin", zap.String("install", install.ID), zap.Error(err))
		}
		for _, t := range targets {
			view.RunOn.MachineIDs = append(view.RunOn.MachineIDs, t.MachineID)
			view.RunOn.Targets = append(view.RunOn.Targets, wire.PluginRunTarget{MachineID: t.MachineID,
				MachineName: a.machineDisplayName(t.MachineID), State: t.State, Code: t.Code.String, PendingVersion: t.PendingVersion.String})
		}
	}
	if manifest.App != nil {
		app := &wire.PluginApp{
			Entry: manifest.App.Entry, NavDefault: manifest.App.Nav.Default,
			Uses: append([]string{}, manifest.App.Uses...), Opens: "/apps/" + install.Name,
			CanOpen: manifest.App.Opens,
			Views:   make([]wire.PluginAppView, 0, len(manifest.App.Views)),
		}
		if app.NavDefault == "" {
			app.NavDefault = "shown"
		}
		for _, item := range manifest.App.Views {
			app.Views = append(app.Views, wire.PluginAppView{Name: item.Name, Title: wire.LocalText(item.Title)})
		}
		for _, handler := range manifest.App.FileHandlers {
			app.FileHandlers = append(app.FileHandlers, wire.PluginFileHandler{
				View: handler.View, Extensions: slices.Clone(handler.Extensions), MaxBytes: handler.MaxBytes, ExtractTool: handler.ExtractTool,
			})
		}
		if len(app.FileHandlers) > 0 {
			choices, err := a.fileHandlerChoices(ctx, actor)
			if err != nil {
				a.log.Warn("unable to read file handler choices", zap.Error(err))
			}
			for _, ext := range slices.Sorted(maps.Keys(choices)) {
				if choices[ext] == install.ID {
					app.SelectedExtensions = append(app.SelectedExtensions, ext)
				}
			}
		}
		if machine := addonLocalMachine(install.Origin); machine != "" {
			app.NeedsMachine = a.machineDisplayName(machine)
			if app.NeedsMachine == "" {
				app.NeedsMachine = machine
			}
		}
		view.App = app
	}
	if manifest.Notify != nil {
		view.Notify = &wire.PluginNotify{
			SendTool: manifest.Notify.SendTool, TestTool: manifest.Notify.TestTool, Events: slices.Clone(manifest.Notify.Events),
		}
	}
	a.addConnectView(ctx, actor, install, service, manifest, &view)
	if service.AuthKind != "none" {
		view.CredentialState = "needs_binding"
		if binding, err := a.mcpReadBinding(ctx, service.ID, actor); err == nil {
			switch mcpBindingAccess(service, binding, mcpNow()) {
			case "authorized":
				view.CredentialState = "ready"
				if view.Connection != nil {
					view.CredentialState = connectedCredentialState(connectionStatus(install, manifest, service, binding, mcpNow()), connectionDeadline(service, binding), mcpNow())
				}
			case "expired", "revoked":
				view.CredentialState = binding.State
			}
		}
	}
	_ = json.Unmarshal(install.MissingTools, &view.MissingTools)
	_ = json.Unmarshal(install.AvailableDiff, &view.AvailableDiff)
	if (install.State == "failed" || install.State == "broken") && !addonPermanent(install.Code.String) {
		view.Retryable = true
		next, scheduled := a.addons.retryAt(install.ID)
		waiting := install.RunKind == "machine" && !a.addonMachineReady(install.RunMachineID.String)
		if install.multiTarget() {
			next, scheduled = a.addons.retryAt(install.ID + "/" + install.RunMachineID.String)
		}
		if scheduled && !waiting && addonAutoRetry(install.Code.String) {
			view.AutoRetryAt = next.UTC().Format(time.RFC3339)
		}
	}
	for _, card := range manifest.Cards {
		view.Cards = append(view.Cards, wire.PluginCard{ID: card.ID, Position: card.Position, Kind: card.Kind, Title: wire.LocalText(card.Title)})
	}
	a.addDependencyView(ctx, actor, install, manifest, &view)
	a.addAppPermissionView(ctx, actor, install, manifest, &view.Permissions)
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
			// Checked before the credential is read: nothing is sent to a
			// recipient the installer has not agreed to.
			agreed, err := a.installerAgreed(ctx, install, service, manifest)
			if err != nil {
				return result, err
			}
			if !agreed {
				return result, mcpFailure("mcp_binding_expired", "")
			}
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
			rows, err = a.mcp.upstream.listTools(ctx, prepared, install.InstalledBy, binding.version(), credential, true)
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
		if forward, forwarded := manifest.Forwards[name]; forwarded {
			// The listing only says the way in is open. What is behind it is
			// neither compared nor remembered.
			if slices.ContainsFunc(rows, func(row mcpCatalogTool) bool { return row.Name == forward.Tool }) {
				for _, toolName := range slices.Sorted(maps.Keys(manifest.Tools)) {
					definition := manifest.Tools[toolName]
					if definition.Server != name {
						continue
					}
					if reported[toolName] {
						return result, addonProblem{Code: "mcp_input_invalid", Field: "tools." + toolName}
					}
					reported[toolName] = true
					if !definition.Internal {
						result.tools = append(result.tools, forwardedRow(install.ToolPrefix, toolName, definition, service.Scope))
					}
				}
			}
			continue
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
	if install.Source != "third_party" {
		revoked, err := a.addonReleaseRevoked(ctx, install.Name, install.Version)
		switch {
		case err != nil:
			a.failAddonPrepare(ctx, install, install.Version, "plugin_start_failed")
			return
		case revoked:
			a.revokeAddonInstall(ctx, install)
			return
		}
	}
	if install.multiTarget() {
		a.dispatchAddonTargets(ctx, install.ID, nil)
		return
	}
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
			a.failAddonPrepareAfter(ctx, install, install.Version, opsFailureCode(err), addonRetryAfter(err))
			return
		}
	}
	a.finishAddonPrepare(ctx, install, service, manifest, local)
}

// addonRetryAfter is the retry hint a preparation failure carries, if any.
func addonRetryAfter(err error) int {
	var problem addonProblem
	if errors.As(err, &problem) {
		return problem.RetryAfterSec
	}
	return 0
}

func (a *App) finishAddonPrepare(ctx context.Context, install addonInstall, service mcpService, manifest *addon.Manifest, local map[string]json.RawMessage) {
	a.finishAddonPrepareWith(ctx, install, service, manifest, local, nil)
}

func (a *App) finishAddonPrepareWith(ctx context.Context, install addonInstall, service mcpService, manifest *addon.Manifest,
	local map[string]json.RawMessage, hooks *addonFinishHooks) {
	fail := func(code string) { a.failAddonPrepare(ctx, install, install.Version, code) }
	if hooks != nil {
		fail = hooks.fail
	}
	catalog, err := a.collectAddonTools(ctx, install, service, manifest, local)
	if err != nil {
		fail(opsFailureCode(err))
		return
	}
	previous := install.UpdatedAtMS
	install.UpdatedAtMS = mcpNow()
	install.PrepareID = sql.NullString{}
	install.State, install.Code = "active", sql.NullString{}
	install.storeToolCatalog(manifest, catalog)
	// A version that waited for a new connection keeps the member's settings.
	prior, err := a.mcp.store.listTools(ctx, service.ID)
	if err != nil {
		fail(opsFailureCode(err))
		return
	}
	keepToolSettings(catalog.tools, prior, false)
	err = a.addons.updateInstall(ctx, install, previous, func(tx *sql.Tx) error {
		if hooks != nil {
			if err := hooks.commit(tx, install); err != nil {
				return err
			}
		}
		return replaceAddonCatalog(ctx, tx, service.ID, install.ID, "enabled", catalog.tools)
	})
	if err != nil {
		if !errors.Is(err, errAddonInstallChanged) {
			a.log.Warn("unable to commit plugin preparation", zap.String("install", install.ID), zap.Error(err))
		}
		return
	}
	a.addons.clearRetry(install.ID)
	if manifest.TakesConnection() {
		a.settleAddonConnectCards(ctx, install, service)
	}
	a.notifyMCPChanged(ctx, []string{install.InstalledBy})
}

func (a *App) queueBoundRemoteAddon(ctx context.Context, install addonInstall, service mcpService) error {
	if !install.awaitsAccount() || install.PrepareID.Valid {
		return nil
	}
	manifest, err := install.manifest()
	if err != nil || !needsBoundRemote(manifest) {
		return err
	}
	if agreed, err := a.installerAgreed(ctx, install, service, manifest); err != nil || !agreed {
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

// awaitsAccount: only connecting an account lets this plugin be prepared. An
// update does not change that until it is done.
func (install addonInstall) awaitsAccount() bool {
	return install.State == "installing" && install.Code.String == "mcp_binding_required"
}

func (install addonInstall) manifest() (*addon.Manifest, error) {
	var manifest addon.Manifest
	if err := json.Unmarshal(install.ManifestJSON, &manifest); err != nil {
		return nil, err
	}
	return &manifest, nil
}

func storeAddonViews(ctx context.Context, writer mcpSQLWriter, install addonInstall, candidate addonCandidate, now int64) error {
	if addonLocalMachine(install.Origin) != "" || len(candidate.ViewBodies) == 0 {
		return nil
	}
	return putUIViewsTx(ctx, writer, candidate.ViewBodies, now)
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
	for i := range out {
		// Legacy defaults stay in the database for rollback. The live
		// package advertises its tool prefix, including for those defaults.
		if out[i].ExposedName == service.Name+"__"+out[i].Name {
			out[i].ExposedName = install.ToolPrefix + "_" + out[i].Name
		}
	}
	var missing []string
	if len(install.MissingTools) > 0 {
		if err := json.Unmarshal(install.MissingTools, &missing); err != nil {
			return nil, err
		}
	}
	out = slices.DeleteFunc(out, func(row mcpCatalogTool) bool { return slices.Contains(missing, row.Name) })
	for _, name := range slices.Sorted(maps.Keys(manifest.Tools)) {
		tool := manifest.Tools[name]
		if _, exists := prior[name]; exists || slices.Contains(missing, name) {
			continue
		}
		schema := tool.InputSchema // only a forwarded tool brings its own
		if schema == nil {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		out = append(out, mcpCatalogTool{
			Name: name, ExposedName: install.ToolPrefix + "_" + name,
			Title: addOnLabel(tool.Label), Description: addOnLabel(tool.Description),
			Access: "open", Risk: tool.Risk, ReadOnly: tool.Risk == "read",
			InputSchema: schema,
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

// addOnLabelFor is the label in the reader's language, or the one there is.
func addOnLabelFor(label addon.LocalText, locale agenttext.Locale) string {
	if locale == agenttext.ZH && label.ZH != "" {
		return label.ZH
	}
	return addOnLabel(label)
}

func (a *App) addonInvocationState(ctx context.Context, install addonInstall) error {
	revoked, err := a.addonReleaseRevoked(ctx, install.Name, install.Version)
	if err != nil {
		return addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	if revoked {
		return addonProblem{Code: "plugin_revoked", AvailableVersion: install.AvailableVersion.String}
	}
	switch install.State {
	case "active":
		return nil
	case "revoked":
		return addonProblem{Code: "plugin_revoked", AvailableVersion: install.AvailableVersion.String}
	case "disabled":
		return addonProblem{Code: "plugin_disabled"}
	default:
		if install.awaitsAccount() {
			return addonProblem{Code: install.Code.String}
		}
		return addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
}

type addonProblem struct {
	Code   string
	Field  string
	Reason string
	// Next says what to do about it, when the code alone does not.
	Next          string
	RetryAfterSec int
	InstallID     string
	ServiceID     string
	NeedCore      string
	Use           string
	// AvailableVersion names the newer version that replaces a revoked one.
	AvailableVersion string
	// CurrentVersion is the version a conditional write lost to.
	CurrentVersion *int64
	// Permission is the app permission a refused call lacks.
	Permission string
	// Relay says the result that came with the error answers the caller.
	Relay, listed bool
	// said is the plugin's own refusal, credentials removed. Only applications
	// are shown it when the code answers for it elsewhere.
	said string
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

type addonFiles struct {
	PluginJSON, MCPJSON []byte
	Skill               string
	Icons               map[string][]byte
	ViewBodies          map[string][]byte
}

func addonPackageFiles(data []byte) (addonFiles, error) {
	var files addonFiles
	mismatch := addonProblem{Code: "plugin_package_mismatch"}
	r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return files, mismatch
	}
	files.Icons = make(map[string][]byte)
	files.ViewBodies = make(map[string][]byte)
	seen := make(map[string]bool)
	for _, f := range r.File {
		name := f.Name
		if strings.HasPrefix(name, "com.lumenlan.kite/ui/") && strings.HasSuffix(name, ".html") {
			if seen[name] || !f.Mode().IsRegular() || f.UncompressedSize64 > addon.MaxViewBytes {
				return addonFiles{}, mismatch
			}
			seen[name] = true
			reader, err := f.Open()
			if err != nil {
				return addonFiles{}, mismatch
			}
			body, err := io.ReadAll(io.LimitReader(reader, addon.MaxViewBytes+1))
			_ = reader.Close()
			if err != nil || len(body) > addon.MaxViewBytes {
				return addonFiles{}, mismatch
			}
			files.ViewBodies[name] = body
			continue
		}
		if name == "assets/icon.svg" || name == "assets/icon.png" {
			if seen[name] {
				delete(files.Icons, name)
				continue
			}
			seen[name] = true
			if !f.Mode().IsRegular() || f.UncompressedSize64 > addon.MaxIconBytes {
				continue
			}
			reader, err := f.Open()
			if err != nil {
				continue
			}
			body, err := io.ReadAll(io.LimitReader(reader, addon.MaxIconBytes+1))
			_ = reader.Close()
			if err == nil && len(body) <= addon.MaxIconBytes {
				files.Icons[name] = body
			}
			continue
		}
		isSkill := strings.HasPrefix(name, "skills/") && path.Base(name) == "SKILL.md" && strings.Count(name, "/") == 2
		if name != "plugin.json" && name != "mcp.json" && !isSkill {
			continue
		}
		if seen[name] || (isSkill && files.Skill != "") || !f.Mode().IsRegular() || f.UncompressedSize64 > 1<<20 {
			return addonFiles{}, mismatch
		}
		seen[name] = true
		reader, err := f.Open()
		if err != nil {
			return addonFiles{}, mismatch
		}
		body, err := io.ReadAll(io.LimitReader(reader, (1<<20)+1))
		_ = reader.Close()
		if err != nil || len(body) > 1<<20 {
			return addonFiles{}, mismatch
		}
		switch name {
		case "plugin.json":
			files.PluginJSON = body
		case "mcp.json":
			files.MCPJSON = body
		default:
			files.Skill = string(body)
		}
	}
	if len(files.PluginJSON) == 0 || len(files.MCPJSON) == 0 {
		return addonFiles{}, mismatch
	}
	return files, nil
}

func (a *App) addonDownload() *http.Client {
	a.addons.mu.RLock()
	defer a.addons.mu.RUnlock()
	return a.addons.download
}

func (a *App) resolveAddonCandidate(ctx context.Context, input addonInstallInput) (addonCandidate, error) {
	sources := 0
	if input.Name != "" {
		sources++
	}
	if input.URL != "" {
		sources++
	}
	if input.Path != "" {
		sources++
	}
	if sources != 1 || input.URL != "" && input.Version != "" || input.Path != "" && input.Version != "" {
		return addonCandidate{}, addonProblem{Code: "mcp_input_invalid", Field: "name"}
	}
	if input.Path != "" {
		if input.MachineID == "" {
			return addonCandidate{}, addonProblem{Code: "mcp_input_invalid", Field: "machineId"}
		}
		return a.packLocalCandidate(ctx, input.actor, input)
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
		data, err := downloadAddon(ctx, client, input.URL, 1<<20, input.Scope)
		if err != nil {
			return addonCandidate{}, addonDownloadProblem(err)
		}
		if json.Unmarshal(data, &candidate.Release) != nil {
			return addonCandidate{}, addonProblem{Code: "mcp_input_invalid", Field: "url"}
		}
		candidate.Release.Source = "third_party"
	}
	release := candidate.Release
	if a.addonNeedsNewerCore(release.MinCore) {
		return addonCandidate{}, addonProblem{Code: "plugin_protocol_unsupported", NeedCore: release.MinCore}
	}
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
		data, err = downloadAddon(ctx, client, artifact.URL, addonArchiveLimit, input.Scope)
		if err != nil {
			return addonCandidate{}, addonDownloadProblem(err)
		}
	} else {
		data, err = a.readAddonArtifact(ctx, artifact)
	}
	if err != nil {
		return addonCandidate{}, err
	}
	if !addonMatchesDigest(data, artifact.SHA256) {
		return addonCandidate{}, addonProblem{Code: "plugin_package_mismatch"}
	}
	files, err := addonPackageFiles(data)
	if err != nil {
		return addonCandidate{}, err
	}
	if !addonMatchesDigest(files.PluginJSON, release.ManifestSHA256) {
		return addonCandidate{}, addonProblem{Code: "plugin_package_mismatch"}
	}
	manifest, err := addon.Parse(files.PluginJSON, files.MCPJSON)
	if err != nil {
		var inputErr *addon.InputError
		switch {
		case errors.Is(err, addon.ErrProtocolUnsupported):
			return addonCandidate{}, addonProblem{Code: "plugin_protocol_unsupported", NeedCore: release.MinCore}
		case errors.Is(err, addon.ErrRequiresUnsupported):
			return addonCandidate{}, addonProblem{Code: "plugin_requires_unsupported"}
		case errors.As(err, &inputErr):
			return addonCandidate{}, addonProblem{Code: "mcp_input_invalid", Field: inputErr.Field}
		default:
			return addonCandidate{}, err
		}
	}
	if manifest.Name != release.Name || manifest.Version != release.Version || manifest.Protocol != release.Protocol {
		return addonCandidate{}, addonProblem{Code: "plugin_package_mismatch"}
	}
	// From 1.3 an agent has to be able to read how to use a plugin it installs.
	if files.Skill == "" && manifest.NeedsGuide() {
		return addonCandidate{}, addonProblem{Code: "plugin_package_mismatch", Field: "skills"}
	}
	if err := a.validateAddonAppManifest(manifest); err != nil {
		return addonCandidate{}, err
	}
	if manifest.App != nil {
		for _, view := range manifest.App.Views {
			body, ok := files.ViewBodies[view.File]
			if !ok || addon.CheckView(body) != nil {
				return addonCandidate{}, addonProblem{Code: "plugin_package_mismatch"}
			}
			sum := sha256.Sum256(body)
			candidate.Views = append(candidate.Views, appViewRecord{
				Name: view.Name, File: view.File, Sha256: hex.EncodeToString(sum[:]), Bytes: len(body),
			})
			if candidate.ViewBodies == nil {
				candidate.ViewBodies = make(map[string][]byte)
			}
			candidate.ViewBodies[view.File] = body
		}
	}
	if icon, ok := addon.SelectIcon(files.Icons); ok {
		candidate.Icon, manifest.Icon = &icon, &icon.IconRef
	}
	candidate.Manifest, candidate.Skill = manifest, files.Skill
	return candidate, nil
}

func (a *App) cacheAddonIcon(ctx context.Context, candidate addonCandidate) {
	if candidate.Icon == nil || a.addons.db == nil {
		return
	}
	if err := a.addons.putIcon(ctx, *candidate.Icon, candidate.Release.Source != "third_party", time.Now()); err != nil {
		a.log.Warn("Plugin icon could not be stored", zap.String("plugin", candidate.Manifest.Name), zap.Error(err))
	}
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
		if release.Name == "" {
			return release, "", addonProblem{Code: "not_found"}
		}
		revoked, err := a.addonReleaseRevoked(ctx, release.Name, release.Version)
		if err != nil {
			return addon.Release{}, "", addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
		}
		if revoked {
			return addon.Release{}, "", addonProblem{Code: "plugin_revoked"}
		}
	} else {
		revoked, failed := a.addonRevokedCheck(ctx)
		release, _ = latestAddonRelease(catalog.index, name, "", revoked)
		if *failed {
			return addon.Release{}, "", addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
		}
		if release.Name == "" {
			return release, "", addonProblem{Code: "not_found"}
		}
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
	data, err := downloadAddon(ctx, &signedClient, origin.String(), 1<<20, "user")
	if err != nil {
		return addon.Release{}, "", addonProblem{Code: "plugin_signature_invalid"}
	}
	signature, err := downloadAddon(ctx, &signedClient, origin.String()+".sig", 4096, "user")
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
		return wire.PluginView{}, addonProblem{Code: "plugin_revoked", AvailableVersion: install.AvailableVersion.String}
	}
	prior := install
	if addonMultiCapable(manifest) && (install.RunKind == "machine" && (runOn == nil || runOn.Kind == "machine") ||
		runOn != nil && runOn.Kind == "machine") {
		return a.setAddonTargetsState(ctx, actor, install, service, manifest, state, runOn)
	}
	move := runOn != nil && (runOn.Kind != install.RunKind || runOn.MachineID != install.RunMachineID.String)
	if runOn != nil && (runOn.AllMachines || len(runOn.MachineIDs) > 1) {
		return wire.PluginView{}, addonProblem{Code: "plugin_run_location_not_allowed"}
	}
	if move {
		options := addonRunOptions(addonCandidate{Manifest: manifest, Release: addon.Release{Source: string(install.Source)}})
		if state != "active" || !slices.Contains(options, runOn.Kind) || (runOn.Kind == "machine") != (runOn.MachineID != "") {
			return wire.PluginView{}, addonProblem{Code: "plugin_run_location_not_allowed"}
		}
		// A folder's files are only on the computer it was installed from.
		if machine := addonLocalMachine(install.Origin); machine != "" && runOn.MachineID != machine {
			return wire.PluginView{}, addonProblem{Code: "plugin_run_location_not_allowed"}
		}
		if err := a.authorizeAddonRunOn(actor, *runOn); err != nil {
			return wire.PluginView{}, err
		}
		install.RunKind, install.RunMachineID = runOn.Kind, mcpNullableString(runOn.MachineID)
		install.RunAllMachines = false
	} else if runOn != nil && runOn.Kind == "machine" && runOn.MachineID == "" {
		return wire.PluginView{}, addonProblem{Code: "plugin_run_location_not_allowed"}
	}
	previous := install.UpdatedAtMS
	install.UpdatedAtMS = max(mcpNow(), previous+1)
	_, pinned := a.opsPin(service.CatalogID)
	backfilled := pinned && service.CreatedAt < install.CreatedAtMS
	switch state {
	case "active":
		switch {
		case move, install.State == "disabled" && (install.RunKind == "machine" || install.RunKind == "cloud" && !backfilled):
			install.State = "installing"
			install.PrepareID = mcpNullableString(newOpsID(time.Now())[3:])
			install.PendingVersion, install.PendingSinceMS = sql.NullString{}, sql.NullInt64{}
		case install.State == "active":
			return a.addonView(ctx, actor, install, service, manifest), nil
		case install.State == "disabled":
			install.State = state
		case install.State == "failed", install.State == "broken":
			if addonPermanent(install.Code.String) {
				return wire.PluginView{}, addonProblem{Code: install.Code.String}
			}
			install.State = "installing"
			install.PrepareID = mcpNullableString(newOpsID(time.Now())[3:])
		default:
			return wire.PluginView{}, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
		}
	case "disabled":
		if install.State != "active" && install.State != "disabled" && install.Code.String != addonWaitingMachine {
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
	var withdrawn []opsCall
	var left []string
	if err := a.addons.updateInstall(ctx, install, previous, func(tx *sql.Tx) error {
		if move && prior.multiTarget() {
			var err error
			if left, err = targetMachinesTx(ctx, tx, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM addon_install_targets WHERE install_id=?", id); err != nil {
				return err
			}
		}
		if err := setAddonLinkedState(ctx, tx, service.ID, id, linked); err != nil || install.State != "disabled" {
			return err
		}
		var err error
		withdrawn, err = withdrawAppOpsCallsTx(ctx, tx, id, "", actor, "web")
		return err
	}); err != nil {
		return wire.PluginView{}, err
	}
	a.postWithdrawnOpsCalls(ctx, withdrawn)
	if install.State == "disabled" {
		a.addons.clearRetry(id)
	}
	if move || install.State == "disabled" {
		// A moved install leaves nothing behind on its old holder.
		a.stopAddon(prior, "", move)
		for _, machine := range left {
			a.stopAddonOn(machine, wire.AddonStop{InstallID: id, Remove: true})
		}
		a.mcp.upstream.dropService(service.ID)
	}
	if install.State == "installing" {
		go a.prepareAddon(a.backgroundParent(), install, service, manifest)
	}
	a.notifyMCPChanged(ctx, []string{install.InstalledBy})
	return a.addonView(ctx, actor, install, service, manifest), nil
}

// addonPermanent reports the failure codes that the same version can never
// recover from; every other failure may succeed on retry.
func addonPermanent(code string) bool {
	switch code {
	case "plugin_package_mismatch", "plugin_signature_invalid", "plugin_protocol_unsupported", "plugin_run_location_not_allowed":
		return true
	default:
		return false
	}
}

// addonAutoRetry reports whether automatic retry handles a recoverable code;
// backfill failures keep their own retry.
func addonAutoRetry(code string) bool {
	return !addonPermanent(code) && !strings.HasPrefix(code, "backfill_")
}

// addonMachineReady reports whether a computer can take plugin frames now.
func (a *App) addonMachineReady(machine string) bool {
	if a.hub == nil || machine == "" {
		return false
	}
	conn, online := a.hub.DaemonConn(machine)
	return online && conn.addonHost != nil
}

// addonRevokedCheck adapts addonReleaseRevoked for latestAddonRelease: a
// lookup error counts as revoked and is reported through failed.
func (a *App) addonRevokedCheck(ctx context.Context) (revoked func(name, version string) bool, failed *bool) {
	failed = new(bool)
	return func(name, version string) bool {
		revoked, err := a.addonReleaseRevoked(ctx, name, version)
		if err != nil {
			*failed = true
		}
		return revoked || err != nil
	}, failed
}

// addonReleaseRevoked checks a release against the current directory and the
// durable revocation table. Callers treat an error as revoked.
func (a *App) addonReleaseRevoked(ctx context.Context, name, version string) (bool, error) {
	a.addons.mu.RLock()
	index := a.addons.catalog.index
	a.addons.mu.RUnlock()
	if index != nil {
		if _, revoked := index.Revoked(name, version); revoked {
			return true, nil
		}
	}
	if a.addons.db == nil {
		return false, nil
	}
	_, err := a.addons.getRevocation(ctx, name, version)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	default:
		return false, err
	}
}

func (a *App) stopAddon(install addonInstall, version string, remove bool) {
	stop := wire.AddonStop{InstallID: install.ID, Version: version, Remove: remove}
	if version != "" {
		stop.PackageSha256 = installPackageSHA(install, a.addonPlatform(install))
	}
	if install.RunKind == "cloud" {
		if client := a.addonRunner.Load(); client != nil {
			ctx, cancel := context.WithTimeout(a.backgroundParent(), 10*time.Second)
			defer cancel()
			_, _ = client.post(ctx, "/v1/stop", stop, nil)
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
	frame, err := wire.NewFrame(wire.TypeAddonStop, stop)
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
	err = a.removeWithGrants(ctx, service, func(unmoved func(*sql.Tx) error) error {
		machines, err := a.addons.deleteInstall(ctx, install, func(tx *sql.Tx) error {
			if err := lockAddonService(ctx, tx, service.ID, install.ID); err != nil {
				return err
			}
			if err := unmoved(tx); err != nil {
				return err
			}
			var err error
			calls, err = withdrawOpsDecisionsInTx(ctx, tx, service.ID, actor, via)
			if err != nil {
				return err
			}
			asked, err := withdrawAppOpsCallsTx(ctx, tx, id, "", actor, via)
			if err != nil {
				return err
			}
			calls = append(calls, asked...)
			return deleteAddonService(ctx, tx, service.ID, id)
		})
		if err != nil {
			return err
		}
		a.addons.clearRetry(install.ID)
		a.stopAddon(install, "", true)
		for _, machine := range machines {
			a.addons.clearRetry(install.ID + "/" + machine)
			if machine != install.RunMachineID.String {
				a.stopAddonOn(machine, wire.AddonStop{InstallID: install.ID, Remove: true})
			}
		}
		if machine := addonLocalMachine(install.Origin); machine != "" {
			a.syncAddonLocalKeepForMachine(a.backgroundParent(), machine)
		}
		a.mcp.upstream.dropService(service.ID)
		return nil
	})
	if err != nil {
		return err
	}
	after := context.WithoutCancel(ctx)
	a.withdrawAddonConnectCards(after, install, service)
	a.closeAppPermissionCards(after, install.InstalledBy, install.ID, connectAnswerCanceled, decisionByRelay)
	a.postWithdrawnOpsCalls(after, calls)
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
		a.revokeAddonInstall(ctx, install)
	}
}

// revokeAddonInstall moves an install whose version was revoked to revoked and
// stops it wherever it runs.
func (a *App) revokeAddonInstall(ctx context.Context, install addonInstall) {
	service, err := a.addonService(ctx, install.ID)
	if err != nil {
		return
	}
	previous := install.UpdatedAtMS
	install.State, install.Code, install.UpdatedAtMS = "revoked", mcpNullableString("plugin_revoked"), mcpNow()
	install.PendingVersion, install.PendingSinceMS, install.PrepareID = sql.NullString{}, sql.NullInt64{}, sql.NullString{}
	var machines []string
	if err := a.addons.updateInstall(ctx, install, previous, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE addon_install_targets SET state='revoked', code=NULL, prepare_id=NULL,
			prepare_started_at_ms=NULL, pending_version=NULL WHERE install_id=?`, install.ID); err != nil {
			return err
		}
		var err error
		if machines, err = targetMachinesTx(ctx, tx, install.ID); err != nil {
			return err
		}
		return setAddonLinkedState(ctx, tx, service.ID, install.ID, "disabled")
	}); err == nil {
		a.addons.clearRetry(install.ID)
		a.stopAddon(install, "", false)
		for _, machine := range machines {
			if machine != install.RunMachineID.String {
				a.stopAddonOn(machine, wire.AddonStop{InstallID: install.ID})
			}
		}
		a.mcp.upstream.dropService(service.ID)
		a.notifyMCPChanged(ctx, []string{install.InstalledBy})
	}
}

func (a *App) addonUpdateCandidate(ctx context.Context, actor string, install addonInstall, old *addon.Manifest, version string) (addonCandidate, addon.PluginDiff, error) {
	input := addonInstallInput{Name: install.Name, Version: version, actor: actor}
	if machine := addonLocalMachine(install.Origin); machine != "" {
		rest, _ := strings.CutPrefix(install.Origin, "kite-local://")
		_, folder, _ := strings.Cut(rest, "/")
		input = addonInstallInput{Path: folder, MachineID: machine, Scope: "user", actor: actor}
	} else if install.Source == "third_party" {
		input = addonInstallInput{URL: install.Origin, Scope: install.Scope, actor: actor}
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
	diff.ConnectChanged = connectionOutgrown(install, old, candidate.Manifest)
	if old.ToolPrefix != candidate.Manifest.ToolPrefix {
		diff.Changed = append(diff.Changed, wire.PluginRiskChange{Tool: old.ToolPrefix, Field: "toolPrefix", From: old.ToolPrefix, To: candidate.Manifest.ToolPrefix})
	}
	return candidate, diff, nil
}

func (a *App) upgradeAddon(ctx context.Context, actor, id, version, previewHash string, confirmed bool) (wire.PluginInstallResult, error) {
	install, service, manifest, err := a.getAddon(ctx, actor, id, true)
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	candidate, diff, err := a.addonUpdateCandidate(ctx, actor, install, manifest, version)
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	local := addonLocalMachine(install.Origin) != ""
	frozen := candidate.preview(addonInstallInput{}).PreviewHash
	if addonFolderUnchanged(install, candidate) {
		if err := a.dropAddonOffer(ctx, &install); err != nil {
			return wire.PluginInstallResult{}, err
		}
		// The person confirmed contents the folder no longer holds.
		if previewHash != "" && previewHash != frozen {
			return wire.PluginInstallResult{}, addonProblem{Code: "plugin_preview_stale"}
		}
		view := a.addonView(ctx, actor, install, service, manifest)
		return wire.PluginInstallResult{Status: "already_installed", Plugin: &view}, nil
	}
	if (!local && !newerAddonVersion(candidate.Manifest.Version, install.Version)) || install.PendingVersion.Valid {
		return wire.PluginInstallResult{}, addonProblem{Code: "plugin_preview_stale"}
	}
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
	if install.State == "active" {
		install.Code = sql.NullString{} // how the last update ended says nothing about this one
	}
	install.PendingSinceMS = sql.NullInt64{Int64: now.UnixMilli(), Valid: true}
	install.PrepareID = mcpNullableString(newOpsID(now)[3:])
	if install.multiTarget() {
		// With no computer to prepare it, the installed version stays as it is.
		machines, err := a.eligibleAddonMachines(ctx, install, false)
		if err != nil {
			return wire.PluginInstallResult{}, err
		}
		if len(machines) == 0 {
			return wire.PluginInstallResult{}, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 30}
		}
		install.PrepareID = sql.NullString{}
	}
	if install.PendingCandidateJSON, err = encodeAddonCandidate(candidate); err != nil {
		return wire.PluginInstallResult{}, err
	}
	a.cacheAddonIcon(ctx, candidate)
	// The view bodies are stored by content now; the row only names them.
	if err := a.addons.updateInstall(ctx, install, previous, func(tx *sql.Tx) error {
		return storeAddonViews(ctx, tx, install, candidate, now.UnixMilli())
	}); err != nil {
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
	if previous.RunKind == "cloud" {
		a.addons.cloudPreparing.Store(previous.PrepareID.String, struct{}{})
		defer a.addons.cloudPreparing.Delete(previous.PrepareID.String)
	}
	if next.Source != "third_party" {
		revoked, err := a.addonReleaseRevoked(ctx, next.Name, next.Version)
		switch {
		case err != nil:
			a.failAddonPrepare(ctx, previous, next.Version, "plugin_start_failed")
			return
		case revoked:
			a.failAddonPrepare(ctx, previous, next.Version, "plugin_revoked")
			return
		}
	}
	if previous.multiTarget() {
		a.dispatchAddonTargets(ctx, previous.ID, nil)
		return
	}
	if previous.RunKind == "machine" {
		if err := a.sendMachineAddonPrepare(next); err != nil {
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
	next.AppViewsJSON = candidate.appViewsJSON()
	return next
}

// addonFinishHooks lets one computer of several settle an installation:
// its failure stays its own and its target commits with the installation.
type addonFinishHooks struct {
	fail   func(code string)
	commit func(tx *sql.Tx, next addonInstall) error
}

func (a *App) finishAddonUpgrade(ctx context.Context, previous addonInstall, service mcpService, candidate addonCandidate, local map[string]json.RawMessage) {
	a.finishAddonUpgradeWith(ctx, previous, service, candidate, local, nil)
}

func (a *App) finishAddonUpgradeWith(ctx context.Context, previous addonInstall, service mcpService, candidate addonCandidate,
	local map[string]json.RawMessage, hooks *addonFinishHooks) {
	fail := func(version, code string) { a.failAddonPrepare(ctx, previous, version, code) }
	if hooks != nil {
		fail = func(_, code string) { hooks.fail(code) }
	}
	next := addonUpgradeInstall(previous, candidate)
	// Before anything is read with a credential.
	if err := a.recordAgreedRecipients(ctx, previous, service); err != nil {
		fail(next.Version, opsFailureCode(err))
		return
	}
	service = addonServiceOf(service, next, candidate.Manifest)
	// A version that sends the account somewhere new takes over, then waits to
	// be connected again before it is prepared.
	var waiting bool
	var catalog addonToolCatalog
	var err error
	if needsBoundRemote(candidate.Manifest) {
		var agreed bool
		agreed, err = a.installerAgreed(ctx, next, service, candidate.Manifest)
		waiting = err == nil && !agreed
	}
	if err == nil && !waiting {
		catalog, err = a.collectAddonTools(ctx, next, service, candidate.Manifest, local)
	}
	// Nor does a version that needs an account wait for one to take over.
	if needsBoundRemote(candidate.Manifest) && opsFailureCode(err) == "mcp_binding_required" {
		waiting, catalog, err = true, addonToolCatalog{}, nil
	}
	if err != nil {
		fail(next.Version, opsFailureCode(err))
		return
	}
	next.UpdatedAtMS = mcpNow()
	next.PendingVersion, next.PendingSinceMS, next.PrepareID = sql.NullString{}, sql.NullInt64{}, sql.NullString{}
	next.AvailableVersion, next.AvailableDiff = sql.NullString{}, nil
	next.State, next.Code = "active", sql.NullString{}
	switch {
	case previous.State == "disabled":
		next.State = "disabled"
	case waiting:
		next.State, next.Code = "installing", mcpNullableString("mcp_binding_required")
	}
	next.storeToolCatalog(candidate.Manifest, catalog)
	prior, err := a.mcp.store.listTools(ctx, service.ID)
	if err != nil {
		fail(next.Version, opsFailureCode(err))
		return
	}
	prefixChanged := previous.ToolPrefix != next.ToolPrefix
	tools := catalog.tools
	if waiting {
		tools = slices.Clone(prior)
	}
	keepToolSettings(tools, prior, prefixChanged)
	if waiting && prefixChanged {
		for i := range tools {
			tools[i].ExposedName = next.ToolPrefix + "_" + tools[i].Name
		}
	}
	newKey := addonPrefixKey{scope: next.Scope, scopeID: next.ScopeID, prefix: next.ToolPrefix}
	if prefixChanged {
		err := a.addonCanClaim(candidate.Manifest, next.Source, next.Scope, next.ScopeID, next.ID, false)
		if err == nil {
			err = a.addons.claim(newKey, addon.PrefixConflict{InstallID: next.ID, ServiceID: service.ID})
		}
		if err != nil {
			fail(next.Version, opsFailureCode(addonLoadProblem(err)))
			return
		}
	}
	a.cacheAddonIcon(ctx, candidate)
	err = a.addons.updateInstall(ctx, next, previous.UpdatedAtMS, func(tx *sql.Tx) error {
		if err := storeAddonViews(ctx, tx, next, candidate, next.UpdatedAtMS); err != nil {
			return err
		}
		state := "enabled"
		if next.State != "active" {
			state = "disabled"
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM addon_file_handler_prefs WHERE install_id=? AND ext NOT IN ("+
			mcpSQLSlots(len(manifestExtensions(candidate.Manifest))+1)+")", append([]any{next.ID, ""},
			manifestExtensions(candidate.Manifest)...)...); err != nil {
			return err
		}
		if hooks != nil {
			if err := hooks.commit(tx, next); err != nil {
				return err
			}
		}
		if err := updateAddonServiceManifest(ctx, tx, service); err != nil {
			return err
		}
		if err := replaceAddonSkill(ctx, tx, next, service, candidate, state); err != nil {
			return err
		}
		if err := pruneAppGrants(ctx, tx, next.ID, askedPermissions(candidate.Manifest), next.UpdatedAtMS); err != nil {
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
		fail(next.Version, code)
		return
	}
	if prefixChanged {
		a.addons.release(addonPrefixKey{scope: previous.Scope, scopeID: previous.ScopeID, prefix: previous.ToolPrefix}, previous.ID)
	}
	a.mcp.upstream.dropService(service.ID)
	a.notifyMCPChanged(ctx, []string{next.InstalledBy})
	a.askAfterUpgrade(ctx, previous, next, candidate.Manifest)
	if hooks != nil {
		return // each computer drops its old package as it reaches the new one
	}
	parent := a.backgroundParent()
	a.addonInvokes.waitForPackage(parent, previous.ID, previous.Version, installPackageSHA(previous, a.addonPlatform(previous)))
	a.stopAddon(previous, previous.Version, false)
	if machine := addonLocalMachine(next.Origin); machine != "" {
		a.syncAddonLocalKeepForMachine(parent, machine)
	}
}

// keepToolSettings carries what the member set for a tool into its new listing.
func keepToolSettings(tools, prior []mcpCatalogTool, prefixChanged bool) {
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
}

func addonServiceID(actor, key string) string {
	return "mcp_" + uuid.NewSHA1(uuid.NameSpaceURL, []byte(opsDigest([]byte(actor), []byte(key)))).String()
}

func (a *App) sweepAddonPreparations(ctx context.Context, now time.Time) {
	if a.addons.db == nil {
		return
	}
	a.startAddonTargets(ctx)
	a.sweepAddonTargets(ctx, now)
	cutoff := now.Add(-addonTargetTimeout).UnixMilli()
	installs, err := a.addons.listTimedOut(ctx, cutoff)
	if err != nil {
		a.log.Warn("unable to check pending plugin preparations", zap.Error(err))
		return
	}
	for _, install := range installs {
		previous := install.UpdatedAtMS
		install.UpdatedAtMS = now.UnixMilli()
		version := install.Version
		stopping, stop := install, true
		if install.PendingSinceMS.Valid && install.PendingSinceMS.Int64 <= cutoff {
			version = install.PendingVersion.String
			stopping, stop = a.failedAddonCandidate(install)
			install.PendingVersion = sql.NullString{}
			install.PendingSinceMS = sql.NullInt64{}
			if !install.awaitsAccount() {
				install.Code = mcpNullableString("upgrade_timeout")
			}
		} else {
			install.State = "failed"
			install.Code = mcpNullableString("prepare_timeout")
		}
		install.PrepareID = sql.NullString{}
		if err := a.addons.updateInstall(ctx, install, previous, nil); err == nil {
			if install.State == "failed" {
				a.addons.noteRetryFailure(install.ID, 0, now)
				if service, err := a.addonService(ctx, install.ID); err == nil {
					a.settleAddonConnectCards(ctx, install, service)
				}
			}
			if stop {
				a.stopAddon(stopping, version, false)
			}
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

// addonRetryBatch caps how many installs one sweep retries.
const addonRetryBatch = 16

// retryRecoverableAddons runs from the per-minute ops sweep: it retries failed
// or broken installs whose code can recover once their backoff is due and
// their holder is reachable, and reconciles the cloud runner.
func (a *App) retryRecoverableAddons(ctx context.Context, now time.Time) {
	if a.addons.db == nil || !a.opsEnabled() {
		return
	}
	cloudReady := a.checkAddonRunner(ctx, now)
	a.retryAddonTargets(ctx, now)
	installs, err := a.addons.listRecoverable(ctx, 100)
	if err != nil {
		a.log.Warn("unable to list recoverable plugins", zap.Error(err))
		return
	}
	started := 0
	for _, install := range installs {
		if started == addonRetryBatch {
			return
		}
		if install.multiTarget() {
			continue // each of its computers retries on its own
		}
		if next, scheduled := a.addons.retryAt(install.ID); scheduled && now.Before(next) {
			continue
		}
		switch install.RunKind {
		case "machine":
			if !a.addonMachineReady(install.RunMachineID.String) {
				continue
			}
		case "cloud":
			if !cloudReady {
				continue
			}
		}
		started++
		if _, err := a.setAddonState(ctx, install.InstalledBy, install.ID, "active", nil); err != nil {
			a.addons.noteRetryFailure(install.ID, 0, now)
			a.log.Info("plugin retry was not started", zap.String("install", install.ID), zap.Error(err))
		}
	}
}

// checkAddonRunner reports whether the cloud runner is healthy. When it turns
// healthy, and every 10 minutes after, its inventory is reconciled.
func (a *App) checkAddonRunner(ctx context.Context, now time.Time) bool {
	runner := a.addonRunner.Load()
	healthy := false
	if runner == nil {
		a.startAddonRunner(a.backgroundParent())
	} else {
		healthy = runner.healthy(ctx)
	}
	a.addons.mu.Lock()
	recovered := healthy && !a.addons.runnerHealthy
	due := healthy && (recovered || now.Sub(a.addons.runnerCheckedAt) >= 10*time.Minute)
	a.addons.runnerHealthy = healthy
	if due {
		a.addons.runnerCheckedAt = now
	}
	a.addons.mu.Unlock()
	if due {
		inventory, err := runner.inventory(ctx)
		if err != nil {
			a.log.Info("unable to read the plugin runner inventory", zap.Error(err))
			return healthy
		}
		a.reconcileAddonHolder(ctx, addonHolder{
			platform: addonRunnerPlatform,
			realtime: recovered,
			current:  func() bool { return a.addonRunner.Load() == runner },
			stop: func(stop wire.AddonStop) {
				stopCtx, cancel := context.WithTimeout(a.backgroundParent(), 10*time.Second)
				defer cancel()
				_, _ = runner.post(stopCtx, "/v1/stop", stop, nil)
			},
		}, inventory)
	}
	return healthy
}

// addonCatalogNames contains names and prefixes reserved by the official directory.
type addonCatalogNames map[string]struct{}
