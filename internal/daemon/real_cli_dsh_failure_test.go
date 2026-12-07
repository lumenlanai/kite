package daemon

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// 本真机门由主持在 Linux 执行，不进 CI，不需要任何密钥（auth 子用例用编造的固定无效值）：
// KITE_REAL_CLI_TEST=1 KITE_DSH_BIN=<patched DSH> go test ./apps/kite-daemon/ -run '^TestRealCLI_DSH_Failure$' -v
// 只有 auth 一条：余额不足无法稳定复现，由映射用例 TestDSHStructuredFailureMapping 覆盖，真实场景由用户真机验收；
// 429 同样由映射用例覆盖（HTTP_429、RATE_LIMIT → agent_rate_limited）。

// dshRealInvalidAuthKey 形状像 DeepSeek 密钥、明显无效；auth 子用例用它，不读任何环境变量。
const dshRealInvalidAuthKey = "sk-kite-invalid-0000000000000000"

func TestRealCLI_DSH_Failure(t *testing.T) {
	requireRealCLI(t)
	if !dshRealEnabled(t, false) {
		return
	}
	for _, tc := range []struct {
		name   string
		key    func(t *testing.T) string
		code   string
		status int
	}{
		{"auth", func(*testing.T) string { return dshRealInvalidAuthKey }, wire.DSRErrorAgentAuthFailed, 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := tc.key(t)
			t.Setenv("DEEPSEEK_API_KEY", key)
			frames := make(chan wire.Frame, 32)
			h, w, l, records := dshRealDirs(t)
			r := startDSHReal(t, h, w, l, records, "", "read-only", nil, func(r *dshRealRig) {
				r.s.rawEmit = func(f wire.Frame) {
					if f.Type != wire.TypeTurnDone {
						return
					}
					select {
					case frames <- f:
					default:
					}
				}
			})
			r.submit("Reply with one word.")
			timer := time.NewTimer(dshRealTimeout)
			defer timer.Stop()
			for {
				select {
				case f := <-frames:
					if f.Type != wire.TypeTurnDone {
						continue
					}
					var done wire.TurnDone
					if err := f.Decode(&done); err != nil {
						t.Fatal(err)
					}
					if done.Code != tc.code || done.Failure == nil {
						t.Fatalf("turn code=%q failure present=%v", done.Code, done.Failure != nil)
					}
					var data wire.FailureData
					if err := json.Unmarshal(done.Failure.Data, &data); err != nil || data.Failure == nil || data.Failure.Status != tc.status {
						t.Fatalf("provider status does not equal %d", tc.status)
					}
					return
				case <-timer.C:
					t.Fatal("timed out waiting for turn.done")
				case <-r.ctx.Done():
					t.Fatal("DSH process deadline exceeded")
				}
			}
		})
	}
}
