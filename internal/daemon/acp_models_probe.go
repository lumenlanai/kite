package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"go.uber.org/zap"
	"golang.org/x/mod/semver"

	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/wire"
)

const (
	acpModelsProbeTimeout = 30 * time.Second
	acpModelsGrace        = 2 * time.Second
	acpProbeNewEvery      = 24 * time.Hour
)

var acpModelsProbeSlots = make(chan struct{}, 2)

type acpProbeState struct {
	session  string
	reusable bool
	newAt    time.Time
}

type acpModelsRead struct {
	models       []string
	modelEfforts map[string][]string
	modelLabels  map[string]string
	groups       map[string]wire.ModelGroup // ACP 选项自带的分组（原生值 -> 分组），没有分组节点为 nil
	status, code string
}

func acpModelValues(options []dshConfigOption) []string {
	models := dshConfigValues(normalizeDSHOptions(options), dshOptModel)
	models = slices.DeleteFunc(models, func(model string) bool { return !wire.ModelValueValid(model) })
	return runtimeSafeCatalogValues(models)
}

func acpModelLabels(options []dshConfigOption, models []string) map[string]string {
	labels := make(map[string]string)
	var collect func([]dshConfigChoice)
	collect = func(choices []dshConfigChoice) {
		for _, choice := range choices {
			if len(choice.Options) != 0 {
				collect(choice.Options)
			} else if slices.Contains(models, choice.Value) && labels[choice.Value] == "" {
				if name := sanitizeACPText(choice.Name, 128); name != "" {
					labels[choice.Value] = name
				}
			}
		}
	}
	for _, option := range normalizeDSHOptions(options) {
		if option.ID == dshOptModel {
			collect(option.Options)
		}
	}
	return labels
}

func readACPModelEfforts(ctx context.Context, peer dshConfigCaller, sessionID string, options []dshConfigOption, models []string) (map[string][]string, bool) {
	var model dshConfigOption
	var hasThoughtLevel bool
	for _, option := range normalizeDSHOptions(options) {
		if option.ID == dshOptModel {
			model = option
		}
		if option.Category == dshCategoryEffort {
			hasThoughtLevel = true
		}
	}
	if !hasThoughtLevel || model.WireID == "" || model.CurrentValue == "" {
		return nil, true
	}
	const modelCallTimeout = 2 * time.Second
	deadline, bounded := ctx.Deadline()
	setModel := func(value string) ([]dshConfigOption, error) {
		callCtx, cancel := context.WithTimeout(ctx, modelCallTimeout)
		defer cancel()
		return setDSHConfigOption(callCtx, peer, sessionID, model.WireID, value, false)
	}
	efforts := make(map[string][]string, len(models))
	attempted := false
	for _, value := range models {
		if ctx.Err() != nil || bounded && time.Until(deadline) < 2*modelCallTimeout {
			break
		}
		attempted = true
		echoed, err := setModel(value)
		if err != nil {
			continue
		}
		var values []string
		for _, option := range normalizeDSHOptions(echoed) {
			if option.Category == dshCategoryEffort {
				values = dshConfigValues([]dshConfigOption{option}, dshOptEffort)
				break
			}
		}
		values = slices.DeleteFunc(values, func(value string) bool { return !wire.EffortValueValid(value) })
		efforts[value] = append([]string{}, runtimeSafeCatalogValues(values)...)
	}
	if !attempted {
		return efforts, true
	}
	_, err := setModel(model.CurrentValue)
	return efforts, err == nil
}

func acpProbeDir(vendor string) (string, bool) {
	path := agentModelsPath()
	if path == "" {
		return "", false
	}
	dir := filepath.Join(filepath.Dir(path), "acp-probe", vendor)
	return dir, os.MkdirAll(dir, 0o700) == nil
}

func probeACPModels(ctx context.Context, vendor string, spec AgentSpec, st acpProbeState, save func(acpProbeState), failureCache ...permissionStartFailures) acpModelsRead {
	failure := func(code string) acpModelsRead {
		return acpModelsRead{status: wire.AgentRunOptionsUnavailable, code: code}
	}
	failed := func(err error) acpModelsRead {
		var response *acp.Error
		switch {
		case errors.As(err, &response) && response.Code == -32000:
			return failure("agent_login_required")
		case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
			return failure("handshake_timeout")
		default:
			return failure("handshake_failed")
		}
	}
	if !acpModelsHandshake(vendor) {
		return failure("handshake_failed")
	}
	if spec.Bin == "" {
		return failure("cli_not_found")
	}
	var failures permissionStartFailures
	if len(failureCache) != 0 {
		failures = failureCache[0]
		if failures.sandboxProbe != nil {
			bin, sandbox, changed := failures.sandboxProbe(spec.Bin)
			spec.Bin = bin
			failures = failures.withSandbox(sandbox.fingerprint)
			if changed {
				// A saved probe session belongs to the previous launch path.
				st = acpProbeState{}
			}
		}
	}

	select {
	case acpModelsProbeSlots <- struct{}{}:
		defer func() { <-acpModelsProbeSlots }()
	case <-ctx.Done():
		return failed(ctx.Err())
	}
	ctx, cancel := context.WithTimeout(ctx, acpModelsProbeTimeout)
	defer cancel()

	profile := agentRows[vendor].acp
	dir, ok := acpProbeDir(vendor)
	if !ok {
		return failure("handshake_failed")
	}
	if profile.minVersion != "" {
		_, version := launchBinVersion(ctx, spec.Bin, nil, dir, "")
		if version != "" && semver.Compare(version, "v"+profile.minVersion) < 0 {
			return failure("cli_too_old")
		}
	}
	args := append(append([]string(nil), profile.argv...), spec.ExtraArgs...)
	cmd := agentExecCmd(ctx, spec.Bin, args)
	cmd.Dir = dir
	setProcGroup(cmd)
	cmd.Cancel = func() error {
		killProcGroup(cmd)
		return nil
	}
	cmd.WaitDelay = 250 * time.Millisecond
	stderr := &tailBuffer{limit: 4096}
	cmd.Stderr = stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return failed(err)
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return failed(err)
	}
	defer out.Close()
	if err := cmd.Start(); err != nil {
		return failed(err)
	}
	type optionUpdate struct {
		SessionID string    `json:"sessionId"`
		Update    dshUpdate `json:"update"`
	}
	updates := make(chan optionUpdate, 8)
	peer := acp.NewPeer(in, out, func(context.Context, acp.Request) (any, *acp.Error) {
		return nil, &acp.Error{Code: -32601, Message: "Method not found"}
	}, func(method string, raw json.RawMessage) {
		if method != "session/update" {
			return
		}
		var update optionUpdate
		if json.Unmarshal(raw, &update) != nil || update.Update.SessionUpdate != "config_option_update" {
			return
		}
		select {
		case updates <- update:
		default:
		}
	})
	go func() { _ = peer.Serve(ctx) }()
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	var sessionID string
	var canClose bool
	defer func() {
		if sessionID != "" && canClose && ctx.Err() == nil {
			closeCtx, cancelClose := context.WithTimeout(ctx, 2*time.Second)
			_ = peer.Call(closeCtx, "session/close", map[string]string{"sessionId": sessionID}, nil)
			cancelClose()
		}
		_ = peer.Close()
		grace := time.NewTimer(3 * time.Second)
		defer grace.Stop()
		select {
		case <-done:
		case <-grace.C:
		case <-ctx.Done():
		}
		killProcGroup(cmd)
		<-done
		if len(stderr.buf) > 0 {
			zap.L().Debug("ACP model probe stderr", zap.String("agent", vendor),
				zap.ByteString("stderr", secretEgressText("", stderr.buf, secretExitLog)))
		}
	}()

	var initialized struct {
		ProtocolVersion int `json:"protocolVersion"`
		AgentInfo       struct {
			Version string `json:"version"`
		} `json:"agentInfo"`
		AgentCapabilities struct {
			LoadSession         bool `json:"loadSession"`
			SessionCapabilities struct {
				Resume json.RawMessage `json:"resume"`
				Close  json.RawMessage `json:"close"`
			} `json:"sessionCapabilities"`
		} `json:"agentCapabilities"`
	}
	initCtx, cancelInit := context.WithTimeout(ctx, 10*time.Second)
	err = peer.Call(initCtx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{"fs": map[string]bool{"readTextFile": false, "writeTextFile": false}, "terminal": false},
		"clientInfo":         map[string]string{"name": "kite-daemon", "version": "0.26.8"},
	}, &initialized)
	cancelInit()
	if err != nil {
		return failed(err)
	}
	if initialized.ProtocolVersion != 1 {
		return failure("handshake_failed")
	}
	advertised := func(raw json.RawMessage) bool {
		return len(raw) != 0 && string(raw) != "null" && string(raw) != "false"
	}
	caps := initialized.AgentCapabilities
	canClose = advertised(caps.SessionCapabilities.Close)
	method := ""
	switch {
	case profile.resume&acpResumeSession != 0 && advertised(caps.SessionCapabilities.Resume):
		method = "session/resume"
	case profile.resume&acpLoadSession != 0 && caps.LoadSession:
		method = "session/load"
	}
	st.reusable = method != ""
	defer func() { save(st) }()

	sessionCtx, cancelSession := context.WithTimeout(ctx, 20*time.Second)
	defer cancelSession()
	params := map[string]any{"cwd": dir, "mcpServers": []any{}}
	var result dshConfigResult
	if st.session != "" && st.reusable {
		params["sessionId"] = st.session
		err = peer.Call(sessionCtx, method, params, &result)
		delete(params, "sessionId")
		if err == nil {
			sessionID = result.SessionID
			if sessionID == "" {
				sessionID = st.session
			}
		}
	}
	if sessionID == "" {
		if sessionCtx.Err() != nil {
			return failed(sessionCtx.Err())
		}
		now := time.Now()
		if now.Sub(st.newAt) < acpProbeNewEvery {
			return failure(wire.ModelsProbeSessionUnavailable)
		}
		st.newAt = now.UTC()
		save(st)
		if err := sessionCtx.Err(); err != nil {
			return failed(err)
		}
		result = dshConfigResult{}
		if err := peer.Call(sessionCtx, "session/new", params, &result); err != nil {
			return failed(err)
		}
		sessionID = result.SessionID
		if sessionID == "" {
			return failure("handshake_failed")
		}
		st.session = sessionID
		save(st)
	}
	if len(failureCache) != 0 && len(profile.factory) != 0 {
		version := permissionCLIVersion(initialized.AgentInfo.Version)
		if version == "" {
			_, version = launchBinVersion(ctx, spec.Bin, nil, dir, "")
		}
		for _, mode := range profile.factory {
			form := profile.permissions[mode]
			if form.setMode == "" && form.configValue == "" {
				continue
			}
			callCtx, cancelCall := context.WithTimeout(ctx, 2*time.Second)
			_, err := profile.applyPermission(callCtx, peer, sessionID, form)
			expired := callCtx.Err() != nil
			cancelCall()
			var refusal *acp.Error
			if err != nil {
				if !expired && (errors.As(err, &refusal) || errors.Is(err, errDSHConfigUnconfirmed)) {
					failures.record(vendor, version, string(mode), permissionRefused)
				}
				continue
			}
			failures.clearRefused(vendor, version, string(mode))
			reset := acpPermissionForm{setMode: "default"}
			if form.configValue != "" {
				reset = acpPermissionForm{configValue: "default"}
			}
			resetCtx, cancelReset := context.WithTimeout(ctx, 2*time.Second)
			_, err = profile.applyPermission(resetCtx, peer, sessionID, reset)
			cancelReset()
			if err != nil {
				st.session = ""
				break
			}
		}
	}
	read := func(models []string, options []dshConfigOption) acpModelsRead {
		efforts, restored := readACPModelEfforts(ctx, peer, sessionID, options, models)
		if !restored {
			st.session = ""
		}
		return acpModelsRead{models: models, modelEfforts: efforts, modelLabels: acpModelLabels(options, models), groups: acpModelGroups(vendor, options, models), status: wire.AgentRunOptionsOK}
	}
	if models := acpModelValues(result.ConfigOptions); len(models) > 0 {
		return read(models, result.ConfigOptions)
	}

	graceCtx, cancelGrace := context.WithTimeout(ctx, acpModelsGrace)
	defer cancelGrace()
	for {
		select {
		case update := <-updates:
			if update.SessionID == "" || update.SessionID == sessionID {
				if models := acpModelValues(update.Update.ConfigOptions); len(models) > 0 {
					return read(models, update.Update.ConfigOptions)
				}
			}
		case <-graceCtx.Done():
			if ctx.Err() != nil {
				return failed(ctx.Err())
			}
			return failure(wire.ModelsACPNoModelOption)
		case <-peer.Done():
			return failure(wire.ModelsACPNoModelOption)
		}
	}
}
