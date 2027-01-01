package relay

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/internal/addonsig"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) registerAddonRoutes(router *gin.Engine, web *gin.RouterGroup) {
	web.GET("/plugins", a.httpListAddons)
	web.GET("/plugins/catalog", a.httpAddonCatalog)
	web.GET("/plugins/file-handler-preferences", a.httpFileHandlerPreferences)
	web.GET("/plugins/icons/:sha256", a.httpAddonIcon)
	web.POST("/plugins/inspect", a.httpInspectAddon)
	web.POST("/plugins", a.httpInstallAddon)
	web.GET("/plugins/:id", a.httpGetAddon)
	web.POST("/plugins/:id", a.httpChangeAddon)
	web.DELETE("/plugins/:id", a.httpUninstallAddon)
	web.GET("/plugins/:id/cards", a.httpAddonCards)
	router.GET("/v1/plugins/packages/:sha256", a.httpAddonPackage)
	router.GET("/v1/addon-files/:token", a.httpAddonFileHandoff)
	a.registerConnectRoutes(web)
}

func addonHTTPResult(c *gin.Context, value any, err error) {
	if err == nil {
		c.JSON(http.StatusOK, value)
		return
	}
	var problem addonProblem
	if !errors.As(err, &problem) {
		writeOpsReply(c, nil, err)
		return
	}
	status := addonHTTPStatus(problem.Code)
	body := gin.H{"code": problem.Code}
	if problem.RetryAfterSec > 0 {
		body["retryAfterSec"] = problem.RetryAfterSec
	}
	if status == http.StatusUnprocessableEntity || status == http.StatusConflict {
		body["retryable"] = false
	}
	if problem.Field != "" {
		body["field"] = problem.Field
	}
	if problem.Reason != "" {
		body["reason"] = problem.Reason
	}
	if problem.InstallID != "" {
		body["installId"] = problem.InstallID
	}
	if problem.ServiceID != "" {
		body["serviceId"] = problem.ServiceID
	}
	if problem.NeedCore != "" {
		body["needCore"] = problem.NeedCore
	}
	if problem.Use != "" {
		body["use"] = problem.Use
	}
	if problem.AvailableVersion != "" {
		body["availableVersion"] = problem.AvailableVersion
	}
	if problem.CurrentVersion != nil {
		body["currentVersion"] = *problem.CurrentVersion
	}
	c.JSON(status, body)
}

// addonAgentMessage says in words what went wrong where the code alone does
// not tell an agent what to do.
func addonAgentMessage(problem addonProblem, locale agenttext.Locale) string {
	switch {
	case problem.Code == "plugin_protocol_unsupported" && problem.NeedCore != "":
		return agenttext.T(locale, "mcp.error.plugin_protocol_unsupported",
			agenttext.P{"version": strings.TrimPrefix(problem.NeedCore, "v")})
	case problem.Code == "plugin_protocol_unsupported":
		return agenttext.T(locale, "mcp.error.plugin_protocol_unsupported.latest", nil)
	case problem.Code == "plugin_dependency_update_first", problem.Code == "plugin_dependency_unavailable" && problem.Field != "":
		return agenttext.T(locale, "mcp.error."+problem.Code, agenttext.P{"name": strings.TrimPrefix(problem.Field, "dependencies.")})
	case problem.CurrentVersion != nil:
		return agenttext.T(locale, "mcp.error."+problem.Code, agenttext.P{"version": strconv.FormatInt(*problem.CurrentVersion, 10)})
	case problem.Field != "url":
		return ""
	}
	switch problem.Code {
	case "mcp_upstream_cert_untrusted":
		return agenttext.T(locale, "mcp.error.plugin_url.cert", nil)
	case "mcp_upstream_unreachable", "mcp_upstream_timeout":
		return agenttext.T(locale, "mcp.error.plugin_url.unreachable", nil)
	case "mcp_upstream_bad_status":
		return agenttext.T(locale, "mcp.error.plugin_url.status", agenttext.P{"status": problem.Reason})
	}
	return ""
}

func addonHTTPStatus(code string) int {
	switch code {
	case "not_found":
		return http.StatusNotFound
	case "plugin_unavailable", "notify_paused":
		return http.StatusServiceUnavailable
	case "plugin_protocol_unsupported", "plugin_signature_invalid", "plugin_package_mismatch",
		"plugin_revoked", "plugin_run_location_not_allowed", "plugin_kind_unsupported", "mcp_service_managed_by_plugin", "mcp_op_moved", "mcp.tool_renamed",
		"plugin_app_uses_forbidden", "plugin_requires_unsupported", "plugin_local_unreadable", "plugin_dependency_nested",
		"plugin_dependency_update_first",
		"app_data_reserved", "secret_like_content":
		return http.StatusUnprocessableEntity
	case "plugin_prefix_taken", "plugin_already_installed", "plugin_preview_stale", "app_data_conflict":
		return http.StatusConflict
	case "app_data_too_large":
		return http.StatusRequestEntityTooLarge
	default:
		return mcpWebStatus(code)
	}
}

func addonRetryable(code string) *bool {
	if status := addonHTTPStatus(code); status == http.StatusConflict || status == http.StatusUnprocessableEntity {
		value := false
		return &value
	}
	return nil
}

func (a *App) listAddons(ctx context.Context, actor string, scope wire.MCPSource, scopeID string, kind wire.PluginKind, manageable bool) ([]wire.PluginView, error) {
	out := make([]wire.PluginView, 0)
	// "app" and "plugin" split the packages by whether they have a view of
	// their own; what people write themselves counts as a plugin.
	switch kind {
	case "", "app", "plugin", "package", "custom_tools", "custom_guide":
	default:
		return out, addonProblem{Code: "mcp_input_invalid", Field: "kind"}
	}
	scope, scopeID, manage, err := a.mcpReadScope(ctx, actor, scope, scopeID)
	if err != nil || manageable && !manage {
		return out, err
	}
	if scope == "" || scope == "user" {
		a.startAddonDefaults(ctx, actor)
	}
	if kind != "app" && kind != "package" {
		e, err := a.resolveMCP(ctx, actor)
		if err != nil {
			return nil, err
		}
		if kind != "custom_guide" {
			for _, service := range e.services {
				if service.Scope != scope || service.ScopeID != scopeID || service.CatalogID != "" || service.AddonInstallID != "" {
					continue
				}
				view, err := customServiceAddon(ctx, &e, service, manage)
				if err != nil {
					return nil, err
				}
				out = append(out, view)
			}
		}
		if kind != "custom_tools" {
			for _, skill := range e.skills {
				if skill.Scope == scope && skill.ScopeID == scopeID && skill.AddonInstallID == "" {
					view := customSkillAddon(&e, skill, manage)
					view.Custom.Body = "" // the body is read per item
					out = append(out, view)
				}
			}
		}
	}
	// Plugin packages are left out while they are switched off; custom items
	// stay listed and manageable.
	if kind == "custom_tools" || kind == "custom_guide" || !a.opsEnabled() {
		return out, nil
	}
	installed, err := a.addons.listScope(ctx, scope, scopeID)
	if err != nil {
		return nil, err
	}
	ctx = withPluginIndex(a.withRunnerAskedOnce(ctx))
	for _, install := range installed {
		manifest, err := install.manifest()
		if err != nil {
			return nil, err
		}
		if kind == "app" && manifest.App == nil || kind == "plugin" && manifest.App != nil {
			continue
		}
		service, err := a.addonService(ctx, install.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, a.addonView(ctx, actor, install, service, manifest))
	}
	// Services still waiting for their package are never apps.
	if kind == "app" {
		return out, nil
	}
	services, err := a.mcp.store.listServices(ctx, scope, scopeID, nil, "")
	if err != nil {
		return nil, err
	}
	for _, service := range services {
		if service.Scope == scope && service.ScopeID == scopeID {
			if view, ok := a.backfillView(service, manage); ok {
				out = append(out, view)
			}
		}
	}
	return out, nil
}

func (a *App) httpListAddons(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, false)
	if ok {
		views, err := a.listAddons(c.Request.Context(), actor, wire.MCPSource(c.Query("scope")), c.Query("scopeId"),
			wire.PluginKind(c.Query("kind")), c.Query("manageable") == "1")
		addonHTTPResult(c, views, err)
	}
}

func (a *App) httpInspectAddon(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	var input struct {
		Name, Version, URL string
		Path, MachineID    string
		Scope              wire.MCPSource
		ScopeID            string
	}
	if decodeStrictJSONBody(c, 8192, &input) != nil {
		addonHTTPResult(c, nil, addonProblem{Code: "mcp_input_invalid"})
		return
	}
	preview, err := a.inspectAddon(c.Request.Context(), actor, addonInstallInput{
		Name: input.Name, Version: input.Version, URL: input.URL, Path: input.Path, MachineID: input.MachineID,
		Scope: input.Scope, ScopeID: input.ScopeID,
	})
	addonHTTPResult(c, preview, err)
}

func (a *App) httpInstallAddon(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	// The choices travel beside the install input, never inside it.
	var body struct {
		addonInstallInput
		Choices map[string]string `json:"choices"`
	}
	if decodeStrictJSONBody(c, 8192, &body) != nil || body.InspectID == "" {
		addonHTTPResult(c, nil, addonProblem{Code: "mcp_input_invalid", Field: "inspectId"})
		return
	}
	input := body.addonInstallInput
	input.choices = body.Choices
	result, err := a.installAddon(c.Request.Context(), mcpCaller{member: actor, via: "web"}, input)
	addonHTTPResult(c, result, err)
}

func (a *App) httpGetAddon(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	id := c.Param("id")
	if a.opsEnabled() && addonCustomKind(id) == "custom_tools" {
		if service, err := a.mcpVisibleService(ctx, actor, id); err == nil {
			_, manageErr := a.mcpAdminService(ctx, actor, id)
			if view, ok := a.backfillView(service, manageErr == nil); ok {
				addonHTTPResult(c, view, nil)
				return
			}
			if service.AddonInstallID != "" {
				id = service.AddonInstallID
			}
		}
	}
	if addonCustomKind(id) != "" {
		view, err := a.getCustomAddon(ctx, actor, id)
		addonHTTPResult(c, view, err)
		return
	}
	install, service, manifest, err := a.getAddon(ctx, actor, id, false)
	if err != nil {
		addonHTTPResult(c, nil, err)
		return
	}
	addonHTTPResult(c, a.addonView(ctx, actor, install, service, manifest), nil)
}

func (a *App) httpChangeAddon(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	ctx, path := c.Request.Context(), c.Param("id")
	if id, ok := strings.CutSuffix(path, ":set-permissions"); ok {
		a.httpSetAppPermissions(c, actor, id)
		return
	}
	if id, ok := strings.CutSuffix(path, ":set-file-handler"); ok {
		a.httpSetFileHandlerPreference(c, actor, id)
		return
	}
	if id, ok := strings.CutSuffix(path, ":set-state"); ok {
		var input struct {
			State string
			RunOn *wire.PluginRunOn
		}
		if decodeStrictJSONBody(c, 4096, &input) != nil {
			addonHTTPResult(c, nil, addonProblem{Code: "mcp_input_invalid"})
			return
		}
		if addonCustomKind(id) != "" {
			if a.opsEnabled() && input.State == "active" && input.RunOn == nil && addonCustomKind(id) == "custom_tools" {
				if service, err := a.mcpAdminService(ctx, actor, id); err == nil {
					if _, ok := a.backfillView(service, true); ok {
						view, err := a.retryBackfillService(ctx, actor, service)
						addonHTTPResult(c, view, err)
						return
					}
				}
			}
			if input.RunOn != nil || input.State != "active" && input.State != "disabled" {
				addonHTTPResult(c, nil, addonProblem{Code: "mcp_input_invalid", Field: "state"})
				return
			}
			result, err := a.changeCustomAddonWeb(ctx, actor, id, input.State)
			addonHTTPResult(c, result, err)
			return
		}
		if input.State == "active" {
			// A manual retry starts the automatic backoff over.
			a.addons.clearRetry(id)
		}
		result, err := a.setAddonState(ctx, actor, id, input.State, input.RunOn)
		addonHTTPResult(c, result, err)
		return
	}
	if id, ok := strings.CutSuffix(path, ":upgrade"); ok {
		if addonCustomKind(id) != "" {
			addonHTTPResult(c, nil, addonProblem{Code: "plugin_kind_unsupported", Use: "kite_get_plugin"})
			return
		}
		var input struct{ Version, PreviewHash string }
		if decodeStrictJSONBody(c, 4096, &input) != nil {
			addonHTTPResult(c, nil, addonProblem{Code: "mcp_input_invalid"})
			return
		}
		result, err := a.upgradeAddon(ctx, actor, id, input.Version, input.PreviewHash, input.PreviewHash != "")
		addonHTTPResult(c, result, err)
		return
	}
	if id, ok := strings.CutSuffix(path, ":check-update"); ok {
		result, err := a.checkAddonUpdate(ctx, actor, id)
		addonHTTPResult(c, result, err)
		return
	}
	addonHTTPResult(c, nil, addonProblem{Code: "not_found"})
}

func (a *App) httpUninstallAddon(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	id := c.Param("id")
	ctx := c.Request.Context()
	if addonCustomKind(id) != "" {
		_, err := a.changeCustomAddonWeb(ctx, actor, id, "delete")
		addonHTTPResult(c, wire.PluginRemoved{InstallID: id, Removed: true}, err)
		return
	}
	kept := a.keptPlugins(ctx, actor, id)
	err := a.uninstallAddon(ctx, actor, id, "web")
	addonHTTPResult(c, wire.PluginRemoved{InstallID: id, Removed: true, KeptPlugins: kept}, err)
}

func (a *App) httpAddonCatalog(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	refresh := c.Query("refresh") == "true" || c.Query("refresh") == "1"
	result, err := a.addonCatalogPage(c.Request.Context(), actor, addonCatalogQuery{
		Query: c.Query("q"), Category: c.Query("category"), Kind: c.Query("kind"), Ext: c.Query("ext"), Cursor: c.Query("cursor"),
		Refresh: refresh,
	})
	addonHTTPResult(c, result, err)
}

type addonCatalogQuery struct {
	Query    string `json:"query,omitempty"`
	Category string `json:"category,omitempty"`
	Kind     string `json:"kind,omitempty"`
	Ext      string `json:"ext,omitempty"`
	Cursor   string `json:"cursor,omitempty"`
	// Refresh rereads the directory first; a successful read is shared for 30
	// seconds and a failed one for 3 seconds.
	Refresh bool `json:"refresh,omitempty"`
}

var addonFileExtension = regexp.MustCompile(`^\.[a-z0-9]{1,12}$`)

// matches says whether a plugin with these facts passes the kind and file
// extension filters.
func (q addonCatalogQuery) matches(app bool, extensions []string) bool {
	return (q.Kind == "" || app == (q.Kind == "app")) && (q.Ext == "" || slices.Contains(extensions, q.Ext))
}

func (a *App) addonCatalogPage(ctx context.Context, actor string, filter addonCatalogQuery) (wire.PluginCatalogPage, error) {
	page := wire.PluginCatalogPage{Items: make([]wire.PluginListing, 0, 20)}
	if filter.Kind != "" && filter.Kind != "app" && filter.Kind != "plugin" {
		return page, addonProblem{Code: "mcp_input_invalid", Field: "kind"}
	}
	if filter.Ext != "" && !addonFileExtension.MatchString(filter.Ext) {
		return page, addonProblem{Code: "mcp_input_invalid", Field: "ext"}
	}
	if !a.opsEnabled() {
		return page, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	if filter.Refresh {
		_ = a.readAddonDirectory(ctx)
	}
	index, _ := a.addonDirectoryNow()
	if index == nil {
		if a.cfg.addonIndexURL == "" {
			page.Unconfigured = true
			return page, nil
		}
		return page, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 30}
	}
	a.startAddonDefaults(ctx, actor)
	query, category, cursor := strings.ToLower(strings.TrimSpace(filter.Query)), filter.Category, filter.Cursor
	names := make(map[string]bool)
	for _, release := range index.Plugins {
		if release.Name > cursor && !names[release.Name] {
			names[release.Name] = true
		}
	}
	ordered := make([]string, 0, len(names))
	for name := range names {
		ordered = append(ordered, name)
	}
	slices.Sort(ordered)
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	revoked, revocationUnknown := a.addonRevokedCheck(ctx)
	read := 0
	for i, name := range ordered {
		if read == 32 || len(page.Items) == 20 {
			page.NextCursor = ordered[i-1]
			break
		}
		// What the directory says about the release that would be installed
		// rules a plugin out without reading its package. A directory that says
		// nothing about apps leaves that to the package.
		if filter.Kind != "" || filter.Ext != "" {
			release, found, _ := a.latestAddonReleaseForCore(index, name, "", revoked)
			if found && !*revocationUnknown && release.App != nil {
				known := filter
				// An app whose directory entry lists no extensions at all may
				// still open this one: only its package can tell.
				if *release.App && release.FileExtensions == nil {
					known.Ext = ""
				}
				if !known.matches(*release.App, release.FileExtensions) {
					continue
				}
			}
		}
		read++
		item, err := a.addonCatalogListing(ctx, index, name)
		if err != nil {
			if ctx.Err() != nil {
				if i == 0 {
					return page, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
				}
				page.NextCursor = ordered[i-1]
				break
			}
			continue
		}
		if !filter.matches(item.App, item.FileExtensions) || category != "" && item.Category != category ||
			query != "" && !strings.Contains(strings.ToLower(item.Name+" "+item.DisplayName.ZH+" "+item.DisplayName.EN+" "+item.Description.ZH+" "+item.Description.EN), query) {
			continue
		}
		// The cached listing is shared, and naming a dependency reads another one.
		item.Dependencies = slices.Clone(item.Dependencies)
		for i, dep := range item.Dependencies {
			item.Dependencies[i].Name = a.pluginName(ctx, nil, dep.Plugin)
		}
		if installed, err := a.addonInstallNamed(ctx, "user", actor, name); err == nil {
			item.InstallID = installed.ID
		}
		page.Items = append(page.Items, item)
	}
	return page, nil
}

func (a *App) addonCatalogListing(ctx context.Context, index *addon.Index, name string) (wire.PluginListing, error) {
	a.addons.mu.RLock()
	listing, found := a.addons.catalog.listings[name]
	found = found && a.addons.catalog.index == index
	a.addons.mu.RUnlock()
	if found {
		return listing, nil
	}
	revoked, failed := a.addonRevokedCheck(ctx)
	release, found, needCore := a.latestAddonReleaseForCore(index, name, "", revoked)
	if *failed {
		return wire.PluginListing{}, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	if !found {
		if needCore != "" {
			return wire.PluginListing{}, addonProblem{Code: "plugin_protocol_unsupported", NeedCore: needCore}
		}
		return wire.PluginListing{}, addonProblem{Code: "not_found"}
	}
	candidate, err := a.resolveAddonCandidate(ctx, addonInstallInput{Name: name, Version: release.Version})
	if err != nil {
		return wire.PluginListing{}, err
	}
	listing = candidate.preview(addonInstallInput{}).Listing
	a.cacheAddonIcon(ctx, candidate)
	a.addons.mu.Lock()
	if a.addons.catalog.index == index {
		if a.addons.catalog.listings == nil {
			a.addons.catalog.listings = make(map[string]wire.PluginListing)
		}
		a.addons.catalog.listings[name] = listing
	}
	a.addons.mu.Unlock()
	return listing, nil
}

func (a *App) httpAddonIcon(c *gin.Context) {
	digest := strings.ToLower(c.Param("sha256"))
	if !addonDigest(digest) || a.addons.db == nil {
		c.Status(http.StatusNotFound)
		return
	}
	icon, err := a.addons.getIcon(c.Request.Context(), digest)
	if errors.Is(err, sql.ErrNoRows) {
		c.Status(http.StatusNotFound)
		return
	}
	if err != nil {
		c.Status(http.StatusServiceUnavailable)
		return
	}
	if icon.Type != "image/svg+xml" && icon.Type != "image/png" {
		c.Status(http.StatusNotFound)
		return
	}
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Content-Security-Policy", "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data:")
	c.Header("Cache-Control", "private, max-age=31536000, immutable")
	c.Header("ETag", `"`+digest+`"`)
	c.Data(http.StatusOK, icon.Type, icon.Body)
}

// storeLocalAddonArtifact keeps a verified package under the relay's addon
// directory so a later machine reconnection or restart can reuse it without
// reading the plugin directory or downloading it again.
func (a *App) storeLocalAddonArtifact(digest string, data []byte) {
	if a.cfg.addonDir == "" || !addonDigest(digest) || !addonMatchesDigest(data, digest) {
		return
	}
	dir := filepath.Join(a.cfg.addonDir, "cache")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".package-*.tmp")
	if err != nil {
		return
	}
	name := tmp.Name()
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(name)
		return
	}
	if err := os.Rename(name, filepath.Join(dir, strings.ToLower(digest)+".zip")); err != nil {
		_ = os.Remove(name)
	}
}

// readCachedAddonArtifact returns a package downloaded and verified earlier.
// Only readAddonArtifact, reached after the revocation check, reads this cache;
// the offline preload fallback reads admin-placed files outside cache/ only.
func (a *App) readCachedAddonArtifact(digest string) ([]byte, bool) {
	if a.cfg.addonDir == "" || !addonDigest(digest) {
		return nil, false
	}
	handle, err := os.Open(filepath.Join(a.cfg.addonDir, "cache", strings.ToLower(digest)+".zip"))
	if err != nil {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(handle, addonArchiveLimit+1))
	_ = handle.Close()
	if err != nil || len(data) > addonArchiveLimit || !addonMatchesDigest(data, digest) {
		return nil, false
	}
	return data, true
}

func (a *App) readAddonArtifact(ctx context.Context, artifact addon.Artifact) ([]byte, error) {
	if !addonDigest(artifact.SHA256) {
		return nil, addonProblem{Code: "plugin_package_mismatch"}
	}
	if data, found := a.readLocalAddonArtifact(artifact.SHA256); found {
		return data, nil
	}
	if data, found := a.readCachedAddonArtifact(artifact.SHA256); found {
		return data, nil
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
	data, err := downloadAddon(ctx, &client, artifact.URL, addonArchiveLimit, "user")
	if err != nil {
		return nil, errMCPUpstreamDenied
	}
	if !addonMatchesDigest(data, artifact.SHA256) {
		return nil, addonProblem{Code: "plugin_package_mismatch"}
	}
	a.storeLocalAddonArtifact(artifact.SHA256, data)
	return data, nil
}

// readLocalAddonArtifact looks up an administrator-placed package by digest in
// KITE_ADDON_DIR, its preload folder, or the readable preload directory shipped
// beside the executable; it never reads the automatic cache/.
func (a *App) readLocalAddonArtifact(digest string) ([]byte, bool) {
	if (a.cfg.addonDir == "" && a.cfg.addonPreloadDir == "") || !addonDigest(digest) {
		return nil, false
	}
	file := strings.ToLower(digest) + ".zip"
	paths := make([]string, 0, 3)
	if a.cfg.addonDir != "" {
		paths = append(paths, filepath.Join(a.cfg.addonDir, file), filepath.Join(a.cfg.addonDir, "preload", file))
	}
	if a.cfg.addonPreloadDir != "" {
		paths = append(paths, filepath.Join(a.cfg.addonPreloadDir, file))
	}
	for _, path := range paths {
		handle, err := os.Open(path)
		if err != nil {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(handle, addonArchiveLimit+1))
		_ = handle.Close()
		if err == nil && len(data) <= addonArchiveLimit && addonMatchesDigest(data, digest) {
			return data, true
		}
	}
	return nil, false
}

func (a *App) httpAddonPackage(c *gin.Context) {
	machine, err := a.authn.Verify(bearerToken(c.Request))
	if err != nil || machine.MachineID == "" {
		c.Status(http.StatusUnauthorized)
		return
	}
	digest := strings.ToLower(c.Param("sha256"))
	if !addonDigest(digest) {
		c.Status(http.StatusNotFound)
		return
	}
	a.addons.mu.RLock()
	index := a.addons.catalog.index
	a.addons.mu.RUnlock()
	var artifact addon.Artifact
	var owner addon.Release
	var releases []addon.Release
	if index != nil {
		releases = index.Plugins
	}
	find := func(release addon.Release) bool {
		for _, candidate := range release.Artifacts {
			if strings.EqualFold(candidate.SHA256, digest) {
				artifact, owner = candidate, release
				return true
			}
		}
		return false
	}
	for _, release := range releases {
		if find(release) {
			break
		}
	}
	if artifact.SHA256 == "" {
		for _, pin := range a.opsPins() {
			if release, err := a.readBackfillRelease(pin); err == nil && find(release) {
				break
			}
		}
	}
	if artifact.SHA256 == "" {
		installed, release, found, err := a.addons.installedArtifact(c.Request.Context(), digest)
		if err != nil {
			c.Status(http.StatusServiceUnavailable)
			return
		}
		if found {
			artifact, owner = installed, release
		} else if index == nil {
			if body, found := a.readLocalAddonArtifact(digest); found {
				c.Data(http.StatusOK, "application/zip", body)
				return
			}
		}
	}
	if artifact.SHA256 == "" {
		c.Status(http.StatusNotFound)
		return
	}
	revoked, err := a.addonReleaseRevoked(c.Request.Context(), owner.Name, owner.Version)
	if err != nil {
		c.Status(http.StatusServiceUnavailable)
		return
	}
	if revoked {
		c.Status(http.StatusNotFound)
		return
	}
	body, err := a.readAddonArtifact(c.Request.Context(), artifact)
	if err != nil {
		addonHTTPResult(c, nil, err)
		return
	}
	c.Data(http.StatusOK, "application/zip", body)
}

func (a *App) httpFileHandlerPreferences(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	choices, err := a.fileHandlerChoices(c.Request.Context(), actor)
	preferences := make([]wire.FileHandlerPreference, 0, len(choices))
	for _, ext := range slices.Sorted(maps.Keys(choices)) {
		preferences = append(preferences, wire.FileHandlerPreference{Extension: ext, InstallID: choices[ext]})
	}
	addonHTTPResult(c, gin.H{"preferences": preferences}, err)
}

func (a *App) httpSetFileHandlerPreference(c *gin.Context, actor, installID string) {
	var input struct {
		Extension string `json:"extension"`
		Selected  *bool  `json:"selected"`
	}
	if decodeStrictJSONBody(c, 4096, &input) != nil || input.Selected == nil {
		addonHTTPResult(c, nil, addonProblem{Code: "mcp_input_invalid"})
		return
	}
	err := a.setFileHandlerSelected(c.Request.Context(), actor, installID, input.Extension, *input.Selected)
	addonHTTPResult(c, gin.H{"ok": true}, err)
}
