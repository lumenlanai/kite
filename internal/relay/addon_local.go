package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/wire"
)

type addonLocalKey struct {
	conn *wsConn
	id   string
}

type addonLocalCalls struct {
	mu    sync.Mutex
	packs map[addonLocalKey]chan wire.AddonPacked
	views map[addonLocalKey]chan wire.AddonView
}

func (p *addonLocalCalls) addPack(key addonLocalKey) chan wire.AddonPacked {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.packs == nil {
		p.packs = make(map[addonLocalKey]chan wire.AddonPacked)
	}
	ch := make(chan wire.AddonPacked, 1)
	p.packs[key] = ch
	return ch
}

func (p *addonLocalCalls) removePack(key addonLocalKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.packs, key)
}

func (p *addonLocalCalls) resolvePacked(conn *wsConn, packed wire.AddonPacked) {
	key := addonLocalKey{conn: conn, id: packed.ReqID}
	p.mu.Lock()
	ch := p.packs[key]
	if ch != nil {
		delete(p.packs, key)
	}
	p.mu.Unlock()
	if ch != nil {
		ch <- packed
	}
}

func (p *addonLocalCalls) addView(key addonLocalKey) chan wire.AddonView {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.views == nil {
		p.views = make(map[addonLocalKey]chan wire.AddonView)
	}
	ch := make(chan wire.AddonView, 1)
	p.views[key] = ch
	return ch
}

func (p *addonLocalCalls) removeView(key addonLocalKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.views, key)
}

func (p *addonLocalCalls) resolveView(conn *wsConn, view wire.AddonView) {
	key := addonLocalKey{conn: conn, id: view.ReqID}
	p.mu.Lock()
	ch := p.views[key]
	if ch != nil {
		delete(p.views, key)
	}
	p.mu.Unlock()
	if ch != nil {
		ch <- view
	}
}

func (p *addonLocalCalls) drop(conn *wsConn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for key := range p.packs {
		if key.conn == conn {
			delete(p.packs, key)
		}
	}
	for key := range p.views {
		if key.conn == conn {
			delete(p.views, key)
		}
	}
}

func addonLocalMachine(origin string) string {
	if rest, ok := strings.CutPrefix(origin, "kite-local://"); ok {
		machine, _, _ := strings.Cut(rest, "/")
		return machine
	}
	return ""
}

func addonLocalMachineFromInstall(install addonInstall) string {
	if machine := addonLocalMachine(install.Origin); machine != "" {
		return machine
	}
	if install.RunKind == "machine" {
		return install.RunMachineID.String
	}
	return ""
}

// addonRunnerPlatform is the platform of the cloud runner.
const addonRunnerPlatform = runtime.GOOS + "-" + runtime.GOARCH

// addonArtifactFor picks the package run on platform. A folder packed on a
// computer is that computer's one package, whatever its platform.
func addonArtifactFor(artifacts []addon.Artifact, platform string) (addon.Artifact, bool) {
	if len(artifacts) == 1 && strings.HasPrefix(artifacts[0].URL, "kite-local:") {
		return artifacts[0], true
	}
	for _, artifact := range artifacts {
		if artifact.Platform == platform {
			return artifact, true
		}
	}
	return addon.Artifact{}, false
}

// addonFolderUnchanged reports that a packed folder is still the package
// install has.
func addonFolderUnchanged(install addonInstall, candidate addonCandidate) bool {
	return addonLocalMachine(install.Origin) != "" &&
		installPackageSHA(install, "") == addonPackageSHA(candidate.Release.Artifacts, "")
}

// dropAddonOffer forgets an update the folder no longer holds. An update under
// way keeps what it started from.
func (a *App) dropAddonOffer(ctx context.Context, install *addonInstall) error {
	if !install.AvailableVersion.Valid || install.PrepareID.Valid || install.PendingVersion.Valid {
		return nil
	}
	install.AvailableVersion, install.AvailableDiff = sql.NullString{}, nil
	err := a.addons.updateInstall(ctx, *install, install.UpdatedAtMS, nil)
	if errors.Is(err, errAddonInstallChanged) {
		return addonProblem{Code: "plugin_preview_stale"}
	}
	return err
}

// addonFolderEdited reports that a folder holds other contents under the
// version install already has. Such an update is offered with that version.
func addonFolderEdited(install addonInstall, candidate addonCandidate) bool {
	return addonLocalMachine(install.Origin) != "" && candidate.Manifest.Version == install.Version &&
		!addonFolderUnchanged(install, candidate)
}

// addonPackageSHA is the digest of the package used on platform, chosen as
// buildAddonPrepare chooses it. The order of the packages means nothing.
func addonPackageSHA(artifacts []addon.Artifact, platform string) string {
	item, ok := addonArtifactFor(artifacts, platform)
	if !ok || !addonDigest(item.SHA256) {
		return ""
	}
	return strings.ToLower(item.SHA256)
}

func installPackageSHA(install addonInstall, platform string) string {
	var artifacts []addon.Artifact
	if json.Unmarshal(install.ArtifactsJSON, &artifacts) != nil {
		return ""
	}
	return addonPackageSHA(artifacts, platform)
}

// addonPlatform is the platform install runs on, empty while its computer is
// not connected. A remote service has only the "any" package.
func (a *App) addonPlatform(install addonInstall) string {
	switch install.RunKind {
	case "cloud":
		return addonRunnerPlatform
	case "machine":
		if a.hub != nil {
			if conn, online := a.hub.DaemonConn(install.RunMachineID.String); online && conn.addonHost != nil {
				return conn.addonHost.Platform
			}
		}
		return ""
	}
	return "any"
}

func (a *App) packLocalAddon(ctx context.Context, actor, machineID, folder string) (wire.AddonPacked, error) {
	if strings.TrimSpace(machineID) == "" {
		return wire.AddonPacked{}, addonProblem{Code: "mcp_input_invalid", Field: "machineId"}
	}
	owned, err := a.ownsMachineStrictChecked(actor, machineID)
	if err != nil {
		return wire.AddonPacked{}, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	if !owned {
		return wire.AddonPacked{}, mcpFailure("mcp_machine_not_owned", "")
	}
	conn, online := a.hub.DaemonConn(machineID)
	if !online {
		return wire.AddonPacked{}, addonProblem{Code: "machine_offline"}
	}
	if conn.addonHost == nil || !conn.addonLocalCap {
		return wire.AddonPacked{}, addonProblem{Code: "machine_outdated"}
	}
	reqID := "pack_" + strings.TrimPrefix(newOpsID(time.Now()), "oc_")
	key := addonLocalKey{conn: conn, id: reqID}
	ch := a.addonLocal.addPack(key)
	defer a.addonLocal.removePack(key)
	frame, err := wire.NewFrame(wire.TypeAddonPack, wire.AddonPack{ReqID: reqID, Path: folder})
	if err != nil || !a.hub.sendToDaemonConn(conn, frame) {
		return wire.AddonPacked{}, addonProblem{Code: "mcp_machine_unavailable"}
	}
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	select {
	case packed := <-ch:
		if packed.Code == "busy" {
			return wire.AddonPacked{}, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 1}
		}
		if packed.Code != "" {
			return wire.AddonPacked{}, addonProblem{Code: "plugin_local_unreadable", Reason: packed.Code}
		}
		if !addonDigest(packed.Sha256) || packed.PluginJSON == "" || packed.MCPJSON == "" {
			return wire.AddonPacked{}, addonProblem{Code: "plugin_local_unreadable", Reason: "unreadable"}
		}
		return packed, nil
	case <-conn.closed:
		return wire.AddonPacked{}, addonProblem{Code: "mcp_machine_unavailable"}
	case <-ctx.Done():
		return wire.AddonPacked{}, addonProblem{Code: "mcp_machine_unavailable"}
	case <-timer.C:
		return wire.AddonPacked{}, addonProblem{Code: "mcp_machine_unavailable"}
	}
}

func (a *App) localAddonView(ctx context.Context, install addonInstall, file, digest string) ([]byte, error) {
	machineID := addonLocalMachineFromInstall(install)
	if machineID == "" {
		return nil, addonProblem{Code: wire.AppErrPackageMissing}
	}
	conn, online := a.hub.DaemonConn(machineID)
	if !online {
		return nil, addonProblem{Code: wire.AppErrMachineOffline}
	}
	if conn.addonHost == nil || !conn.addonAppCap {
		return nil, addonProblem{Code: wire.AppErrMachineUpdateRequired}
	}
	packageSHA := installPackageSHA(install, a.addonPlatform(install))
	if packageSHA == "" {
		return nil, addonProblem{Code: wire.AppErrPackageMissing}
	}
	reqID := "view_" + strings.TrimPrefix(newOpsID(time.Now()), "oc_")
	key := addonLocalKey{conn: conn, id: reqID}
	ch := a.addonLocal.addView(key)
	defer a.addonLocal.removeView(key)
	frame, err := wire.NewFrame(wire.TypeAddonViewGet, wire.AddonViewGet{
		ReqID: reqID, PkgSha256: packageSHA, File: file, Sha256: digest,
	})
	if err != nil || !a.hub.sendToDaemonConn(conn, frame) {
		return nil, addonProblem{Code: wire.AppErrMachineOffline}
	}
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case view := <-ch:
		if !view.Ok || view.Code != "" {
			switch view.Code {
			case "package_missing", "file_missing":
				return nil, addonProblem{Code: wire.AppErrPackageMissing}
			case "digest_mismatch":
				return nil, addonProblem{Code: wire.AppErrViewUnavailable}
			case "busy", "":
				return nil, addonProblem{Code: wire.AppErrMachineOffline}
			default:
				return nil, addonProblem{Code: wire.AppErrMachineOffline}
			}
		}
		body, err := base64.StdEncoding.DecodeString(view.BodyB64)
		if err != nil || len(body) > addon.MaxViewBytes {
			return nil, addonProblem{Code: wire.AppErrViewUnavailable}
		}
		sum := sha256.Sum256(body)
		if !strings.EqualFold(hex.EncodeToString(sum[:]), digest) || addon.CheckView(body) != nil {
			return nil, addonProblem{Code: wire.AppErrViewUnavailable}
		}
		return body, nil
	case <-conn.closed:
		return nil, addonProblem{Code: wire.AppErrMachineOffline}
	case <-ctx.Done():
		return nil, addonProblem{Code: wire.AppErrMachineOffline}
	case <-timer.C:
		return nil, addonProblem{Code: wire.AppErrMachineOffline}
	}
}

func (a *App) sendAddonLocalKeep(machineID string, conn *wsConn) {
	if conn == nil || a.addons.db == nil || !conn.addonLocalCap {
		return
	}
	ctx, cancel := context.WithTimeout(a.backgroundParent(), 5*time.Second)
	defer cancel()
	packages, err := a.addons.localAddonPackages(ctx, machineID)
	if err != nil {
		return
	}
	if packages == nil {
		packages = []string{}
	}
	frame, err := wire.NewFrame(wire.TypeAddonLocalKeep, wire.AddonLocalKeep{Packages: packages})
	if err == nil {
		a.hub.sendToDaemonConn(conn, frame)
	}
}

func (a *App) syncAddonLocalKeepForMachine(ctx context.Context, machineID string) {
	if a.hub == nil || machineID == "" {
		return
	}
	conn, online := a.hub.DaemonConn(machineID)
	if !online || !conn.addonLocalCap {
		return
	}
	a.sendAddonLocalKeep(machineID, conn)
}

func (a *App) packLocalCandidate(ctx context.Context, actor string, input addonInstallInput) (addonCandidate, error) {
	if input.Scope != "" && input.Scope != "user" {
		return addonCandidate{}, mcpFailure("mcp_scope_forbidden", "")
	}
	packed, err := a.packLocalAddon(ctx, actor, input.MachineID, input.Path)
	if err != nil {
		return addonCandidate{}, err
	}
	if packed.Sha256 == "" || packed.PluginJSON == "" || packed.MCPJSON == "" {
		return addonCandidate{}, addonProblem{Code: "plugin_package_mismatch"}
	}
	pluginJSON, mcpJSON := []byte(packed.PluginJSON), []byte(packed.MCPJSON)
	manifest, err := addon.Parse(pluginJSON, mcpJSON)
	if err != nil {
		var inputErr *addon.InputError
		switch {
		case errors.Is(err, addon.ErrProtocolUnsupported):
			return addonCandidate{}, addonProblem{Code: "plugin_protocol_unsupported"}
		case errors.Is(err, addon.ErrRequiresUnsupported):
			return addonCandidate{}, addonProblem{Code: "plugin_requires_unsupported"}
		case errors.As(err, &inputErr):
			return addonCandidate{}, addonProblem{Code: "mcp_input_invalid", Field: inputErr.Field}
		default:
			return addonCandidate{}, err
		}
	}
	origin := "kite-local://" + input.MachineID + "/" + input.Path
	if len(origin) > 512 {
		return addonCandidate{}, mcpFailure("mcp_input_invalid", "")
	}
	manifestSHA := sha256.Sum256(pluginJSON)
	candidate := addonCandidate{
		Release: addon.Release{Name: manifest.Name, Version: manifest.Version, Protocol: manifest.Protocol,
			Source: "third_party", ManifestSHA256: hex.EncodeToString(manifestSHA[:]),
			Artifacts: []addon.Artifact{{Platform: "any", URL: "kite-local:" + input.MachineID, SHA256: packed.Sha256}}},
		Origin: origin,
	}
	if err := a.validateAddonAppManifest(manifest, "third_party"); err != nil {
		return addonCandidate{}, err
	}
	if manifest.App != nil {
		byFile := make(map[string]wire.AddonPackedView, len(packed.Views))
		for _, view := range packed.Views {
			byFile[view.File] = view
		}
		if len(packed.Views) != len(manifest.App.Views) {
			return addonCandidate{}, addonProblem{Code: "plugin_package_mismatch"}
		}
		for _, view := range manifest.App.Views {
			reported, ok := byFile[view.File]
			if !ok || !addonDigest(reported.Sha256) || reported.Bytes < 0 || reported.Bytes > addon.MaxViewBytes {
				return addonCandidate{}, addonProblem{Code: "plugin_package_mismatch"}
			}
			candidate.Views = append(candidate.Views, appViewRecord{
				Name: view.Name, File: view.File, Sha256: reported.Sha256, Bytes: reported.Bytes,
			})
		}
	}
	icons := make(map[string][]byte, len(packed.Icons))
	for name, encoded := range packed.Icons {
		if name != "assets/icon.svg" && name != "assets/icon.png" {
			return addonCandidate{}, addonProblem{Code: "plugin_package_mismatch"}
		}
		body, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(body) > addon.MaxIconBytes {
			return addonCandidate{}, addonProblem{Code: "plugin_package_mismatch"}
		}
		icons[name] = body
	}
	if icon, ok := addon.SelectIcon(icons); ok {
		candidate.Icon, manifest.Icon = &icon, &icon.IconRef
	}
	candidate.Manifest, candidate.Skill = manifest, packed.Skill
	return candidate, nil
}
