package daemon

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// releaseRuntimeKey 释放一次尝试的运行密钥；释放后清空，避免重复释放。
func releaseRuntimeKey(key *runtimeKeyResult) {
	if key.Release != nil {
		key.Release()
		key.Release = nil
	}
}

// releaseRuntimeKeyUnless 在密钥还没有交给 runOnce 时释放首次取得的运行密钥。
func releaseRuntimeKeyUnless(key *runtimeKeyResult, handed *bool) {
	if !*handed {
		releaseRuntimeKey(key)
	}
}

// acquireRemoteAgentKey 取这一次尝试的运行密钥，沿用首启的错误码与剩余时间检查。
func (l *RelayLink) acquireRemoteAgentKey(ctx context.Context, vendor string, processEnv []string, plan runtimeKeyPlan, resp *wire.RemoteAgentResponse) (runtimeKeyResult, bool) {
	key := l.runtimeKeys.EnvFor(ctx, vendor, processEnv, headlessRun, plan)
	if key.Code == "" && key.Identity.Source == "key" && time.Until(startDeadline(ctx)) < 10*time.Second {
		key.Code, key.Reason = wire.RemoteAgentErrorDSHKeyUnavailable, "insufficient_runtime"
	}
	if key.Code == "" && ctx.Err() != nil {
		key.Code, key.Reason = wire.RemoteAgentErrorTimeout, "preparation deadline exceeded"
	}
	if key.Code != "" {
		releaseRuntimeKey(&key)
		resp.Status, resp.ErrorCode, resp.Error = wire.RemoteStatusError, key.Code, key.Reason
		return runtimeKeyResult{}, false
	}
	return key, true
}
