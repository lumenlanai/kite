package relay

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

type agentKeyStub struct {
	state     ext.AgentKeyVaultState
	stateErr  error
	onRelease func(context.Context, string, string, ext.AgentKeyReleaseBody) (ext.RuntimeReleased, error)
	onConfirm func(context.Context, string, string, string) (ext.RuntimeConfirmed, error)
	onClose   func(context.Context, string, string, string) error
	onRevoke  func(context.Context, string, string, uint64) (ext.RuntimeRetired, error)
}

func (k *agentKeyStub) State(context.Context, string) (ext.AgentKeyVaultState, error) {
	return k.state, k.stateErr
}
func (k *agentKeyStub) Release(c context.Context, o, id string, r ext.AgentKeyReleaseBody) (ext.RuntimeReleased, error) {
	return k.onRelease(c, o, id, r)
}
func (k *agentKeyStub) Confirm(c context.Context, o, id, b string) (ext.RuntimeConfirmed, error) {
	return k.onConfirm(c, o, id, b)
}
func (k *agentKeyStub) Close(c context.Context, o, id, r string) error {
	if k.onClose != nil {
		return k.onClose(c, o, id, r)
	}
	return nil
}
func (k *agentKeyStub) Revoke(c context.Context, o, id string, n uint64) (ext.RuntimeRetired, error) {
	return k.onRevoke(c, o, id, n)
}

func agentKeyState(id string, version uint64, consistent bool) ext.AgentKeyVaultState {
	state := ext.AgentKeyVaultState{Contract: "keytail-runtime/1", Tier: "managed", Connected: true, Consistent: consistent, Check: "not_found"}
	if id != "" {
		state.Check = "ok"
		state.KeyVersion = &wire.AgentKeyVersion{BindingID: id, VaultVersion: version}
		state.Binding = &ext.AgentKeyVaultBinding{ID: id, AuthSeq: 1, State: "active", VaultVersion: version}
	}
	if !consistent {
		state.Check = "version_conflict"
	}
	return state
}

type countingKeytail struct {
	*agentKeyStub
	states int
}

func (k *countingKeytail) State(c context.Context, o string) (ext.AgentKeyVaultState, error) {
	k.states++
	return k.agentKeyStub.State(c, o)
}

// 防：释放 / 确认阶段回 version_conflict（提交竞态，或旧密钥保管应用镜像落后）被写成整个账号的 A3，
// 把同账号所有机器一起拦住。账号答案只由 P1 写：释放那次重查一次，确认那次不写。
func TestRuntimeKeyFailureLeavesAccountAnswerToP1(t *testing.T) {
	originalReply := providerKeyReply
	t.Cleanup(func() { providerKeyReply = originalReply })
	providerKeyReply = func(code string) ext.KeyReplyView {
		switch code {
		case "managed_tier_required":
			return ext.KeyReplyView{Failure: wire.AgentKeyFailureManagedTierRequired}
		case "account_private":
			return ext.KeyReplyView{State: "A2", Reason: wire.KeySupportAccountReasonPrivateTier, Row: 4, Code: "private_tier"}
		}
		return ext.KeyReplyView{}
	}
	ctx := context.Background()
	const owner = "alice"
	state := agentKeyState("rb_p1only", 1, true)
	kt := &countingKeytail{agentKeyStub: &agentKeyStub{state: state}}
	keys := newAgentKeyService(newMemAgentKeyRepo(), kt)
	var failed []wire.AgentKeyFailed
	peer := &ext.AgentKeyPeer{ID: "m_p1only", Owner: owner, Name: "pc", Boot: "bootp1only", V2: true, Current: func() bool { return true }, Send: func(f wire.Frame) bool {
		var body wire.AgentKeyFailed
		if f.Type == wire.TypeAgentKeyFailed && f.Decode(&body) == nil {
			failed = append(failed, body)
		}
		return true
	}}
	keys.machineView = func(string) (wire.AgentKeyMachine, bool) {
		return wire.AgentKeyMachine{MachineID: peer.ID, State: "M3"}, true
	}
	if err := keys.Hello(ctx, peer); err != nil {
		t.Fatal(err)
	}
	if err := keys.Recheck(ctx, owner, true); err != nil || keys.answer(owner).Check != "ok" {
		t.Fatal("P1 should answer ok", err)
	}
	material := func(n int) string { return base64.RawURLEncoding.EncodeToString(make([]byte, n)) }
	release := relaytestFrame(t, wire.TypeAgentKeyRelease, wire.AgentKeyRelease{ReqID: "rk_p1only", Agent: "deepseek", BootID: peer.Boot, KeyVersion: state.KeyVersion, RecipientPK: material(32), Verifier: material(32), Locator: material(16)})
	kt.onRelease = func(context.Context, string, string, ext.AgentKeyReleaseBody) (ext.RuntimeReleased, error) {
		return ext.RuntimeReleased{}, &runtimeKeytailError{Code: "version_conflict", Check: "version_conflict", Status: 409}
	}
	before := kt.states
	keys.Handle(ctx, peer, release)
	if got := keys.answer(owner).Check; got != "ok" {
		t.Fatalf("release conflict wrote the account answer: %s", got)
	}
	if kt.states != before+1 {
		t.Fatalf("release conflict must force exactly one P1 recheck: %d -> %d", before, kt.states)
	}
	if len(failed) != 1 || failed[0].Code != wire.AgentKeyFailureKeytailUnreachable || failed[0].RetryAfterSeconds == nil || *failed[0].RetryAfterSeconds != 10 {
		t.Fatalf("release conflict should ask for a retry in 10s: %+v", failed)
	}

	kt.onConfirm = func(context.Context, string, string, string) (ext.RuntimeConfirmed, error) {
		return ext.RuntimeConfirmed{}, &runtimeKeytailError{Code: "authority_changed", Check: "version_conflict", Status: 409}
	}
	before = kt.states
	keys.Handle(ctx, peer, relaytestFrame(t, wire.TypeAgentKeyDelivered, wire.AgentKeyDelivered{ReqID: "rk_p1only2", ReleaseID: "sr_p1only", BootID: peer.Boot}))
	if got := keys.answer(owner).Check; got != "ok" || kt.states != before {
		t.Fatalf("confirm conflict touched the account answer: %s, rechecks %d", got, kt.states-before)
	}
	if len(failed) != 2 || failed[1].Code != wire.AgentKeyFailureSuperseded {
		t.Fatalf("confirm conflict should supersede this start only: %+v", failed)
	}

	kt.onRelease = func(context.Context, string, string, ext.AgentKeyReleaseBody) (ext.RuntimeReleased, error) {
		return ext.RuntimeReleased{}, &runtimeKeytailError{Code: "managed_tier_required", Status: 403}
	}
	keys.Handle(ctx, peer, release)
	if len(failed) != 3 || failed[2].Code != wire.AgentKeyFailureManagedTierRequired {
		t.Errorf("release without check: want managed_tier_required failure frame, got %+v", failed)
	}

	kt.state.Check = "account_private"
	if err := keys.Recheck(ctx, owner, true); err != nil {
		t.Fatal(err)
	}
	support, err := keys.Support(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	if support.AgentKey.Account.State != "A2" || support.AgentKey.Account.Code != "account_private" ||
		support.Account.Reason != wire.KeySupportAccountReasonPrivateTier || support.AgentKey.Actions.CanRetry {
		t.Errorf("account_private: want A2/private tier without retry, got %+v, %+v", support.Account, support.AgentKey)
	}
}
