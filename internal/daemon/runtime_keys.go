package daemon

import (
	"context"
	"os/exec"
	"sync/atomic"

	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/lib/containerspec"
	"github.com/lumenlanai/kite/wire"
)

// Runtime keys belong to the daemon, independently of request_secret sessions.
// ProcSupervisor and RelayLink share one instance; values never enter sessionMeta.
type runtimeKeyPurpose int

const (
	spawnACP runtimeKeyPurpose = iota
	headlessRun
	readinessProbe
	runtimeKeyPoolSize = 256 * 1024
)

// runtimeKeyIdent is the process's captured, non-secret K, never the current K
// looked up after a result arrives. Source is key or local.
type runtimeKeyIdent struct {
	Source         string               `json:"source"`
	KeyVersion     wire.AgentKeyVersion `json:"keyVersion,omitempty"`
	OwnerSub       string               `json:"ownerSub,omitempty"`
	BindingID      string               `json:"bindingId,omitempty"`
	AuthSeq        uint64               `json:"authSeq,omitempty"`
	ItemGeneration uint64               `json:"itemGeneration,omitempty"`
	MachineID      string               `json:"machineId,omitempty"`
	MachineEpoch   uint64               `json:"machineEpoch,omitempty"`
	BootID         string               `json:"bootId,omitempty"`
}

type runtimeKeyResult struct {
	start      func(*exec.Cmd) error
	Env        []string
	Identity   runtimeKeyIdent
	Code       string
	RetryAfter *int
	Reason     string
	ReleaseID  string
	// Release pins exact guard variants for this process. Call only after Wait
	// (or a failed Start), once per result; it is idempotent.
	Release func()
}

// The injection method is the stable D1/W-WIN boundary. Platform initialization
// supplies a value pool and the EXISTING egress guard; never the session-secret pool.
// The acquisition implementation is installed before either caller receives s.
type runtimeKeys struct {
	containerMode      bool
	containerChannel   string
	reportGatewayEvent func(string)
	gateway            atomic.Pointer[platformGateway]
	pool               *secretmem.Pool
	poolFailure        error // why pool is nil
	guard              *secretguard.Guard
	clock              secretClock
	machineReason      string
	service            *runtimeKeyService
}

func (s *runtimeKeys) EnvFor(ctx context.Context, vendor string, base []string, purpose runtimeKeyPurpose, plans ...runtimeKeyPlan) runtimeKeyResult {
	spec, known := containerspec.For(wire.VendorOf(vendor))
	if s != nil && known && containerspec.ChannelAllowed(spec.Agent, "platform") {
		if gateway := s.gateway.Load(); gateway != nil {
			var env []string
			var err error
			if s.containerChannel == "team" {
				env, err = gateway.channelEnvironment(base, purpose)
			} else {
				env, err = gateway.environment(base)
			}
			if err != nil {
				return runtimeKeyResult{Code: "container_channel_unavailable", Reason: "container_channel_unavailable"}
			}
			return runtimeKeyResult{Env: env, Identity: runtimeKeyIdent{Source: "local"}}
		}
		if s.containerMode && (s.containerChannel == "platform" || s.containerChannel == "team") {
			if s.reportGatewayEvent != nil {
				s.reportGatewayEvent("gateway_missing")
			}
			return runtimeUnavailable("container_channel_unavailable")
		}
	}
	if !known || spec.KeyEnv == "" || (!usesPlanKey(wire.VendorOf(vendor)) && (s == nil || !s.containerMode)) {
		return runtimeKeyResult{Env: base, Identity: runtimeKeyIdent{Source: "local"}}
	}
	var plan runtimeKeyPlan
	if len(plans) > 0 {
		plan = plans[0]
	}
	keyEnv := spec.KeyEnv
	if isSelfRuntime(wire.VendorOf(vendor)) {
		keyEnv = dshSavedKeyEnv
	}
	return s.environment(ctx, base, purpose, plan, keyEnv)
}

// Strings in the child environment cannot be erased; drop the daemon's references
// immediately after Start. Never clear an inherited/base slice in place.
func clearEnvSecret(cmd *exec.Cmd) { cmd.Env = nil }

// platformGatewayActive only bypasses the saved-key plan after a model ticket arrived.
func (s *runtimeKeys) platformGatewayActive(vendor string) bool {
	return s != nil && usesPlanKey(wire.VendorOf(vendor)) && s.gateway.Load() != nil
}
