package daemon

import (
	"context"

	"github.com/lumenlanai/kite/ext/daemonext"
)

func (h daemonPluginHost) codexProbeOpen() quotaTransportFactory {
	if h.l.codexAccountOpen != nil {
		return h.l.codexAccountOpen
	}
	return openImageAccountTransport
}

func (h daemonPluginHost) CodexAccount(ctx context.Context, bin string) daemonext.AgentAccount {
	spec := AgentSpec{Bin: bin}
	if bin == "" {
		spec = h.l.cfg.AgentSpecFor("codex")
	}
	account := probeCodexAgentAccount(ctx, spec, h.codexProbeOpen())
	return daemonext.AgentAccount{IdentityType: account.identityType, PlanType: account.planType, Status: account.status, Fingerprint: account.accountFingerprint}
}

func (h daemonPluginHost) CodexQuota(ctx context.Context) daemonext.AgentQuota {
	quota := probeCodexAgentQuota(ctx, h.l.cfg.AgentSpecFor("codex"), h.codexProbeOpen())
	return daemonext.AgentQuota{Status: quota.status, Buckets: quota.buckets}
}

func (h daemonPluginHost) OpenCodexImageRPC(ctx context.Context, dir string) (daemonext.AgentRPC, error) {
	open := h.l.codexImageOpen
	if open == nil {
		open = func(ctx context.Context, bin string, args []string, dir string, env []string) (quotaTransport, error) {
			return newProcTransportWithEnv(ctx, bin, args, dir, env, true)
		}
	}
	transport, e := open(ctx, h.l.cfg.AgentSpecFor("codex").Bin, headlessImageArgs("codex"), dir, appImageEnvironment())
	if e != nil {
		return nil, e
	}
	return agentRPC{transport}, nil
}
