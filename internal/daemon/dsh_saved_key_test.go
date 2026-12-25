package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/lib/secrethpke"
	"github.com/lumenlanai/kite/wire"
)

// dshKeyFake 冒充 DSH 运行包：记下每次启动实际收到的钥匙环境和叠加配置；提问时按真实 DSH 的 ACP 形态回余额不足。
func dshKeyFake(capture string) {
	if slices.Contains(os.Args, "--dump-config") {
		fmt.Print(`- {id: llm-deepseek, config: {baseURL: "http://127.0.0.1:1"}}
- {id: web-search-deepseek, config: {apiKeyEnv: DEEPSEEK_API_KEY, apiKey: fake-literal}}
- {id: web-deepseek-api, config: {apiKeyEnv: DEEPSEEK_API_KEY}}
`)
		return
	}
	seen := map[string]string{"saved": os.Getenv(dshSavedKeyEnv), "plain": os.Getenv("DEEPSEEK_API_KEY")}
	for i, arg := range os.Args {
		if arg == "--patch" && i+1 < len(os.Args) {
			body, _ := os.ReadFile(os.Args[i+1])
			seen["patch"] += string(body)
		}
	}
	line, _ := json.Marshal(seen)
	_ = os.WriteFile(capture, line, 0o600)
	if slices.Contains(os.Args, "headless") {
		fmt.Println("ok")
		return
	}
	_ = acp.NewPeer(os.Stdout, os.Stdin, func(_ context.Context, req acp.Request) (any, *acp.Error) {
		switch req.Method {
		case "session/new":
			return map[string]string{"sessionId": "native"}, nil
		case "session/prompt":
			return nil, &acp.Error{Code: -32603, Message: "Internal error: turn failed: Insufficient Balance",
				Data: json.RawMessage(`{"failure":{"code":"QUOTA","status":402,"requestId":"fake"}}`)}
		}
		return map[string]any{"protocolVersion": 1}, nil
	}, nil).Serve(context.Background())
}

// answerRuntimeKeys 替 relay 应答每一次取钥匙，交出的都是 runtimeSentinel。
func answerRuntimeKeys(t *testing.T, r *runtimeRig) *wire.AgentKeyVersion {
	version := &wire.AgentKeyVersion{BindingID: "rb_fixture", VaultVersion: 1}
	go func() {
		for n := 1; ; n++ {
			var f wire.Frame
			select {
			case <-t.Context().Done():
				return
			case f = <-r.frames:
			}
			switch f.Type {
			case wire.TypeAgentKeyRelease:
				var q wire.AgentKeyRelease
				_ = f.Decode(&q)
				pk, _ := unb64u(q.RecipientPK)
				ready := wire.AgentKeyReady{ReqID: q.ReqID, ReleaseID: fmt.Sprintf("sr_fixture%d", n), BindingID: version.BindingID, KeyVersion: version, AuthSeq: 1, ItemGeneration: 1, MachineEpoch: 1}
				aad, _ := secrethpke.RuntimeAAD(ready.ReleaseID, "user-夹具", version.BindingID, 1, 1, "m_fixture0001", 1, q.BootID, q.ReqID)
				enc, ct, _ := secrethpke.Seal(pk, []byte(secrethpke.RuntimeInfo), aad, []byte(runtimeSentinel))
				ready.Sealed = &wire.AgentKeySealed{Suite: secretSuiteID, Enc: b64u(enc), Ct: b64u(ct)}
				r.s.OnReady(ready)
			case wire.TypeAgentKeyDelivered:
				var d wire.AgentKeyDelivered
				_ = f.Decode(&d)
				r.s.OnConfirmed(wire.AgentKeyConfirmed{ReqID: d.ReqID, ReleaseID: d.ReleaseID})
			}
		}
	}()
	return version
}

// startKeyedDSH 经真实的开对话入口起 bin 指向的运行包；来源是云鸢保存时，钥匙由 answerRuntimeKeys 交出。
func startKeyedDSH(t *testing.T, ctx context.Context, home, bin string, source wire.AgentKeySource) (sup *ProcSupervisor, out *dshOut, version *wire.AgentKeyVersion, sid string) {
	t.Helper()
	lock, _ := agents.DSH()
	t.Setenv(dshBinEnv, bin)
	dshManagerMu.Lock()
	previous := dshManagerInst
	dshManagerInst = newManagedDSHManager(filepath.Join(home, "agents", "dsh"), lock)
	dshManagerMu.Unlock()
	t.Cleanup(func() { dshManagerMu.Lock(); dshManagerInst = previous; dshManagerMu.Unlock() })
	rig := newRuntimeRig(t)
	if source == wire.AgentKeySourceSaved {
		version = answerRuntimeKeys(t, rig)
	}
	out = &dshOut{}
	sup = NewProcSupervisor(ctx, &Config{MachineID: "m_fixture0001", Workspace: home, AgentBins: map[string]AgentSpec{"deepseek-harness": {Bin: bin}}}, out.emit, nil, zap.NewNop())
	sup.runtimeKeys = rig.s
	sup.state = &sessionStateStore{path: filepath.Join(home, string(source)+".json")}
	sid, err := sup.StartAgent(wire.SessionStart{Agent: "deepseek", Workspace: home, Transport: wire.SessionTransportACP, RequestID: "key-" + string(source), KeySource: source, KeyVersion: version})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sup.acpSessionFor(sid).Close(); waitGroupTimeout(&sup.sessWG, closeAllSettleTimeout) })
	return sup, out, version, sid
}

// 保存的钥匙换专用变量名交给 DSH（对话与一次性运行）；本机登录照旧；余额不足要带着原因到达对话。
func TestDSHSavedKeyReachesRuntime(t *testing.T) {
	const localKey = "fake-local-key"
	home := t.TempDir()
	capture := filepath.Join(home, "seen.json")
	self, _ := os.Executable()
	for k, v := range map[string]string{"HOME": home, "DSH_HOME": filepath.Join(home, "dsh"), "XDG_CONFIG_HOME": home, "XDG_DATA_HOME": home,
		"DEEPSEEK_API_KEY": localKey, "KITE_DSH_KEY_FAKE": capture} {
		t.Setenv(k, v)
	}
	for _, source := range []wire.AgentKeySource{wire.AgentKeySourceSaved, wire.AgentKeySourceLocal} {
		t.Run(string(source), func(t *testing.T) {
			saved := source == wire.AgentKeySourceSaved
			check := func(entry string) {
				t.Helper()
				var seen map[string]string
				raw, err := os.ReadFile(capture)
				if err != nil || json.Unmarshal(raw, &seen) != nil {
					t.Fatalf("%s 没有起运行包: %v", entry, err)
				}
				_ = os.Remove(capture)
				patch := seen["patch"]
				if !saved {
					if seen["saved"] != "" || seen["plain"] != localKey || strings.Contains(patch, "apiKeyEnv") {
						t.Fatalf("%s 本机登录时不该改钥匙来源: patch=%q", entry, patch)
					}
					return
				}
				if seen["saved"] != runtimeSentinel || seen["plain"] != "" {
					t.Fatalf("%s 保存的钥匙没有单独交出: 专用变量命中=%v 原变量为空=%v", entry, seen["saved"] == runtimeSentinel, seen["plain"] == "")
				}
				if strings.Count(patch, "apiKeyEnv: "+dshSavedKeyEnv) != 3 || !strings.Contains(patch, "http://127.0.0.1:1") ||
					strings.Contains(patch, "fake-literal") || strings.Contains(patch, runtimeSentinel) {
					t.Fatalf("%s 叠加配置不对: %q", entry, patch)
				}
			}
			sup, out, version, sid := startKeyedDSH(t, t.Context(), home, self, source)
			check("对话")
			sup.acpSessionFor(sid).Deliver(wire.TermDeliver{SessionID: sid, DeliveryID: "d1", Generation: "g1", Text: "hi"})
			var done wire.TurnDone
			eventuallyWithin(t, 20*time.Second, "turn.done", func() bool {
				frames := out.ofType(wire.TypeTurnDone)
				return len(frames) == 1 && frames[0].Decode(&done) == nil && out.last("d1") == "failed/agent_error"
			})
			var receipt wire.TermDelivered
			_ = out.ofType(wire.TypeTermDelivered)[len(out.ofType(wire.TypeTermDelivered))-1].Decode(&receipt)
			if done.Code != wire.DSRErrorAgentQuotaExhausted || !receipt.TurnDoneFollows {
				t.Fatalf("余额不足没有写明: code=%s turnDoneFollows=%v", done.Code, receipt.TurnDoneFollows)
			}
			// 断线重连按账本重放这条回执，标记要还在。
			sent := len(out.ofType(wire.TypeTermDelivered))
			sup.replayDeliveryOutcomes()
			receipts := out.ofType(wire.TypeTermDelivered)
			var replayed wire.TermDelivered
			_ = receipts[len(receipts)-1].Decode(&replayed)
			if len(receipts) == sent || replayed.Reason != wire.DeliverReasonAgentError || !replayed.TurnDoneFollows {
				t.Fatalf("重放的回执丢了标记: replayed=%v reason=%s turnDoneFollows=%v", len(receipts) > sent, replayed.Reason, replayed.TurnDoneFollows)
			}
			link := &RelayLink{cfg: sup.cfg, log: zap.NewNop(), ctx: t.Context(), remote: newRemoteInitiator(), runtimeKeys: sup.runtimeKeys, sup: sup}
			if resp := link.runRemoteAgent(wire.RemoteAgentRequest{ReqID: "one-" + string(source), Agent: "deepseek", Prompt: "hi", KeySource: source, KeyVersion: version}); resp.Error != "" {
				t.Fatalf("一次性运行失败: %s %s", resp.ErrorCode, resp.Error)
			}
			check("一次性运行")
			launch, _ := resolveManagedLaunch("deepseek-harness")
			_, _ = link.probeReadinessCatalog(t.Context(), launch, runtimePlan(source, version)) // 假运行包没有模型目录，只看它收到什么
			check("模型目录探测")
		})
	}
}
