package relay

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// 防：机群快照在 daemon 读循环里同步组装，组装时为 DeepSeek 会话判「能不能换模型」若现场核实，
// 就会在读循环里等那台机器回话——回话正要经同样被卡住的读循环送回来，所有机器一起收不到 pong、
// 60 秒后整体掉线（2026-11-07 生产：核实结果每 10 分钟过期一次，机群每 10 分钟整体断一次）。
// 走真入口 broadcastFleet：核实结果已过期、目标机器永远不回话，快照仍要立刻发出、
// 用旧清单判出「能换模型」，同时后台真的向那台机器发起了一次核实。
// 防：账号级的密钥问题在就绪面板、派活分档、MCP 里说成三种话（甚至说成「没有这个模型」）。
// 同一个原因要在三处同源：就绪面板 key_exchange 一行、分档的 missing=key 与 keyReason、MCP 的行码与可用操作。
func TestReadinessAndDispatchNameAccountKeyProblem(t *testing.T) {
	ctx := context.Background()
	const owner, machine = "alice", "PC-KEYGAP"
	yes := true
	stub := &agentKeyStub{}
	app := newTestApp()
	app.agentKeys = newAgentKeyService(newMemAgentKeyRepo(), stub)
	dc := seedOwnedMachine(app, owner, machine, "")
	app.registry.Connect(machine, "host-"+machine, "~/work", []AgentInfo{{Name: "deepseek", Vendor: "deepseek-harness", Installed: true, State: AgentIdle, Readiness: &yes}}, MachineScope{})
	dc.agentKeyV2 = true

	check := func() wire.AgentReadiness {
		type outcome struct {
			result wire.AgentReadiness
			err    error
		}
		done := make(chan outcome, 1)
		go func() {
			r, err := app.checkAgentReadiness(ctx, owner, machine, "deepseek")
			done <- outcome{r, err}
		}()
		timeout := time.After(5 * time.Second)
		for {
			select {
			case m := <-dc.send:
				var req wire.AgentReadinessCheck
				if m.json.Type != wire.TypeAgentReadinessCheck || m.json.Decode(&req) != nil {
					continue
				}
				reply := wire.AgentReadiness{Version: wire.AgentReadinessVersion, CheckID: req.CheckID, MachineID: machine, Agent: "deepseek",
					Catalog: &wire.ReadinessCatalog{Digest: "d", Default: wire.ReadinessSelection{Model: "deepseek-v4"}, Models: []wire.ReadinessModel{{ID: "deepseek-v4", Label: "V4", Efforts: []string{"high"}, Image: wire.ImageNo}}}}
				for _, id := range []wire.ReadinessItemID{wire.ReadinessRuntime, wire.ReadinessKeyBound, wire.ReadinessKeyExchange, wire.ReadinessKeyValid, wire.ReadinessBalance, wire.ReadinessCatalogItem} {
					reply.Items = append(reply.Items, wire.ReadinessItem{ID: id, State: wire.ReadinessOK})
				}
				app.handleReadinessResponse(machine, mustFrame(t, wire.TypeAgentReadiness, reply))
			case o := <-done:
				if o.err != nil {
					t.Fatal(o.err)
				}
				return o.result
			case <-timeout:
				t.Fatal("readiness check never finished")
			}
		}
	}
	denied := agentKeyState("rb_keygap", 1, true)
	denied.Check = "ai_access_none"
	for _, row := range []struct {
		name             string
		state            ext.AgentKeyVaultState
		err              error
		code             string // 就绪面板 key_exchange 一行与分档 keyReason 的码；空 = 暂时查不到，不当成密钥问题
		mcp              string
		guardUnavailable bool
	}{
		{"mirror behind vault", agentKeyState("rb_keygap", 1, false), nil, wire.DSRErrorKeySyncPending, "key_sync_pending", false},
		{"keytail denies use", denied, nil, wire.DSRErrorKeyNotAllowed, "", false},
		{"keytail unreachable", ext.AgentKeyVaultState{}, errors.New("down"), "", "", false},
		{"machine guard unavailable", agentKeyState("rb_keygap", 1, true), nil, wire.DSRErrorRuntimeGuardUnavailable, "machine_unavailable", true},
	} {
		t.Run(row.name, func(t *testing.T) {
			stub.state, stub.stateErr = row.state, row.err
			if row.guardUnavailable {
				app.registry.Connect(machine, "host-"+machine, "~/work", []AgentInfo{{Name: "deepseek", Vendor: "deepseek-harness", Installed: true, State: AgentIdle, Readiness: &yes,
					RuntimeKey: &wire.AgentRuntimeKeyFacts{Inject: false, MachineReason: wire.AgentRuntimeKeyGuardUnavailable},
				}}, MachineScope{})
			}
			if err := app.agentKeys.Recheck(ctx, owner, true); (err != nil) != (row.err != nil) {
				t.Fatal("recheck", err)
			}
			item := check().Items[2]
			if row.code == "" {
				if item.State != wire.ReadinessUnknown || item.Code != wire.DSRErrorCheckUnavailable {
					t.Fatalf("unreachable keytail must stay unknown: %+v", item)
				}
			} else {
				if item.State != wire.ReadinessFailed || item.Code != row.code {
					t.Fatalf("key_exchange should name %s: %+v", row.code, item)
				}
				result := check()
				for _, i := range []int{3, 4, 5} {
					if result.Items[i].State != wire.ReadinessUnknown {
						t.Fatalf("item %d depends on the key and must be unknown: %+v", i, result.Items[i])
					}
				}
				if result.Catalog != nil || result.Ready {
					t.Fatalf("a blocked key cannot offer a catalog: %+v", result)
				}
			}
			views := app.dispatchTierAvailability(ctx, owner, ext.DispatchTier{Key: "deep", Agent: "deepseek"})
			if len(views) != 1 {
				t.Fatalf("want one machine, got %+v", views)
			}
			if row.code == "" {
				if !views[0].Available || views[0].KeyReason != "" {
					t.Fatalf("a check that cannot be made is not a key problem: %+v", views[0])
				}
			} else if views[0].Available || len(views[0].Missing) != 1 || views[0].Missing[0] != "key" || views[0].KeyReason != row.code {
				t.Fatalf("tier should say key / %s: %+v", row.code, views[0])
			}
			if row.mcp == "" {
				return
			}
			status, err := app.agentKeyStatus(ctx, agentCredential{Owner: owner})
			if err != nil {
				t.Fatal(err)
			}
			rows := status.(map[string]any)["perMachine"].([]map[string]any)
			got := rows[0]["result"].(*agentKeyResult)
			if row.guardUnavailable {
				if got.Code != row.mcp || got.UIRow != 5 {
					t.Fatalf("MCP machine availability row: %+v", got)
				}
				return
			}
			if got.Code != row.mcp || got.UIRow != 6 || len(got.Actions) != 3 || got.Actions[0] != "manage_keytail" {
				t.Fatalf("MCP row: %+v", got)
			}
		})
	}
}
