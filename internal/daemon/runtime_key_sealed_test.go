package daemon

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/lumenlanai/kite/lib/secrethpke"
	"github.com/lumenlanai/kite/wire"
)

func TestRuntimeKeySealedStartsDSH(t *testing.T) {
	if os.Getenv("KITE_TEST_SEALED_CHILD") == "1" {
		if os.Getenv("DEEPSEEK_API_KEY") != runtimeSentinel {
			os.Exit(1)
		}
		return
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	r := newRuntimeRig(t)
	r.pick = func(context.Context) error { t.Error("unexpected external pickup"); return errPickupGone }
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	next := func() wire.Frame {
		select {
		case f := <-r.frames:
			return f
		case <-ctx.Done():
			t.Fatal("runtime frame timeout")
		}
		return wire.Frame{}
	}
	version := wire.AgentKeyVersion{BindingID: "rb_fixture", VaultVersion: 1}
	result := make(chan runtimeKeyResult, 1)
	go func() {
		result <- r.s.EnvFor(ctx, "deepseek-harness", append(os.Environ(), "KITE_TEST_SEALED_CHILD=1"), spawnACP, runtimePlan(wire.AgentKeySourceSaved, &version))
	}()
	var request wire.AgentKeyRelease
	frame := next()
	check(frame.Decode(&request))
	pk, err := unb64u(request.RecipientPK)
	check(err)
	ready := wire.AgentKeyReady{ReqID: request.ReqID, ReleaseID: "sr_fixture", BindingID: version.BindingID, KeyVersion: &version, AuthSeq: 1, ItemGeneration: 1, MachineEpoch: 1}
	aad, err := secrethpke.RuntimeAAD(ready.ReleaseID, "user-夹具", version.BindingID, 1, 1, "m_fixture0001", 1, request.BootID, request.ReqID)
	check(err)
	enc, ct, err := secrethpke.Seal(pk, []byte(secrethpke.RuntimeInfo), aad, []byte(runtimeSentinel))
	check(err)
	ready.Sealed = &wire.AgentKeySealed{Suite: secretSuiteID, Enc: b64u(enc), Ct: b64u(ct)}
	r.s.OnReady(ready)
	if next().Type != wire.TypeAgentKeyDelivered || !r.guard.Holds(ready.ReleaseID) {
		t.Fatal("unguarded delivery")
	}
	r.s.OnConfirmed(wire.AgentKeyConfirmed{ReqID: request.ReqID, ReleaseID: ready.ReleaseID})
	key := <-result
	if key.Code != "" {
		t.Fatal(key.Code)
	}
	defer key.Release()
	// A controlled child observes the same environment and start hook as DSH.
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRuntimeKeySealedStartsDSH$")
	cmd.Env = key.Env
	check(startRuntimeCommand(cmd, key))
	check(cmd.Wait())
}
