package daemon

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/wire"
)

var errSessionAppsUnavailable = errors.New("应用工具暂不可用，请稍后重新连接")

func (l *RelayLink) sessionApps(ctx context.Context, sessionID string) (wire.SessionAppsResponse, error) {
	req := wire.SessionAppsRequest{ReqID: uuid.NewString(), SessionID: sessionID}
	f, err := wire.NewFrame(wire.TypeSessionAppsRequest, req)
	if err != nil {
		return wire.SessionAppsResponse{}, err
	}
	rf, err := l.awaitRemoteResponse(ctx, req.ReqID, f, 8*time.Second, string(f.Type))
	if err != nil {
		return wire.SessionAppsResponse{}, err
	}
	var resp wire.SessionAppsResponse
	if rf.Type != wire.TypeSessionAppsResponse || rf.Decode(&resp) != nil || resp.ReqID != req.ReqID || resp.SessionID != sessionID || resp.Unavailable {
		return wire.SessionAppsResponse{}, errSessionAppsUnavailable
	}
	return resp, nil
}

// One admission path for fresh starts, explicit resumes and process restores.
func (p *ProcSupervisor) prepareSessionApps(sessionID string, meta *sessionMeta) error {
	if !meta.appMCPLoaded && p.loadSessionApps != nil {
		resp, err := p.loadSessionApps(p.ctx, sessionID)
		if err != nil {
			if meta.autoRestore {
				return errSessionAppsUnavailable
			}
			meta.appMCPUnavailable = true
		} else {
			meta.appMCPUnavailable = false
			meta.appMCP, meta.appEnv = resp.AppMCP, resp.AppEnv
		}
	}
	meta.appMCPLoaded = true
	env := validateAppEnv(meta.appEnv)
	access, skipped := validateAppMCPAccess(meta.appMCP, env, p.plugins.textOverlay().Unit("eco.rt.daemon.app_mcp_invalid", nil))
	meta.appEnv = narrowAppEnvToAcceptedServers(env, access, meta.appMCP != nil)
	meta.appMCP = access
	meta.appMCPSkipped = skipped
	return nil
}

func (p *ProcSupervisor) emitSessionAppsNotice(sessionID string, meta sessionMeta) {
	if meta.appMCPUnavailable {
		p.emitSessionError(sessionID, "app_mcp_unavailable", errSessionAppsUnavailable.Error(), "")
	}
	if len(meta.appMCPSkipped) > 0 {
		p.emitSessionError(sessionID, "app_mcp_partial", "以下已连接应用的工具未能装载："+strings.Join(meta.appMCPSkipped, "；"), "")
	}
}

// Refresh only the already admitted server and endpoint. A changed endpoint requires a new
// process configuration; never send a freshly issued token to an old or untrusted endpoint.
func (l *RelayLink) refreshAppMCPCredential(ctx context.Context, callID, server string) (appMCPCredential, bool) {
	old, ok := appMCPCredentials.lookup(callID, server)
	if !ok {
		return appMCPCredential{}, false
	}
	resp, err := l.sessionApps(ctx, callID)
	if err != nil {
		return appMCPCredential{}, false
	}
	env := validateAppEnv(resp.AppEnv)
	access, _ := validateAppMCPAccess(resp.AppMCP, env, l.plugins.textOverlay().Unit("eco.rt.daemon.app_mcp_invalid", nil))
	if access != nil {
		for _, candidate := range access.Servers {
			if candidate.Name == server && candidate.Endpoint == old.Endpoint {
				fresh := appMCPCredential{Endpoint: candidate.Endpoint, Token: env[candidate.TokenEnv]}
				if appMCPCredentials.replace(callID, server, old, fresh) {
					return fresh, true
				}
				if current, ok := appMCPCredentials.lookup(callID, server); ok && current.Endpoint == old.Endpoint && current.Token != old.Token {
					return current, true
				}
				return appMCPCredential{}, false
			}
		}
	}
	appMCPCredentials.removeServer(callID, server)
	return appMCPCredential{}, false
}
