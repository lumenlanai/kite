package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// grokScript 是脚本化的 `grok agent stdio`：记下收到的方法，按表回包。
type grokScript struct {
	lines chan []byte
	sent  []string
	// billing 是 _x.ai/billing 的整行回包里 "result" 或 "error" 的那一段。
	billing string
}

func (s *grokScript) Send(raw []byte) error {
	var m struct {
		ID     int64  `json:"id"`
		Method string `json:"method"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	s.sent = append(s.sent, m.Method)
	body := `"result":{"protocolVersion":1}`
	if m.Method == grokQuotaMethod {
		body = s.billing
	}
	s.lines <- []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,%s}`, m.ID, body))
	return nil
}
func (s *grokScript) Lines() <-chan []byte { return s.lines }
func (s *grokScript) Close() error         { return nil }

// 判据 C3：Grok 的额度来自它自己的只读计费方法，映射成每周 / 计费周期窗口与预付余额；
// 没用 grok.com 账号登录时如实说「无法获取」，不估算。样本按真机核实过的返回结构手写。
func TestGrokQuotaFromBilling(t *testing.T) {
	weekEnd := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC).Unix()
	monthEnd := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	cases := []struct {
		name, billing string
		status        wire.AgentQuotaStatus
		code          string
		used          float64
		source        string
		minutes       int64
		resets        int64
		tier          string
		balance       string
	}{
		{name: "每周额度加预付余额",
			billing: `"result":{"config":{"creditUsagePercent":37.5,"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY","start":"2026-12-07T00:00:00+00:00","end":"2026-12-14T00:00:00+00:00"},"prepaidBalance":{"val":1234}},"subscription_tier":"SuperGrok"}`,
			status:  wire.AgentQuotaStatusOK, used: 37.5, source: "weekly", minutes: 10080, resets: weekEnd, tier: "SuperGrok", balance: "12.34"},
		{name: "月额度只有已用与上限",
			billing: `"result":{"config":{"used":{"val":2500},"monthlyLimit":{"val":10000},"currentPeriod":{"type":"USAGE_PERIOD_TYPE_MONTHLY","start":"2026-12-01T00:00:00+00:00","end":"2027-01-01T00:00:00+00:00"}}}`,
			status:  wire.AgentQuotaStatusOK, used: 25, source: "billing_period", minutes: 31 * 24 * 60, resets: monthEnd},
		{name: "结果再包一层 result",
			billing: `"result":{"result":{"config":{"creditUsagePercent":10,"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY","end":"2026-12-14T00:00:00+00:00"}}}}`,
			status:  wire.AgentQuotaStatusOK, used: 10, source: "weekly", minutes: 10080, resets: weekEnd},
		{name: "没用 grok.com 账号登录",
			billing: `"error":{"code":-32000,"message":"Authentication required: run grok login"}`,
			status:  wire.AgentQuotaStatusNotLoggedIn, code: "grok_login_required"},
		{name: "这一版没有该方法",
			billing: `"error":{"code":-32601,"message":"Method not found"}`,
			status:  wire.AgentQuotaStatusUnsupported, code: "method_not_supported"},
		{name: "什么额度都没返回",
			billing: `"result":{"config":null}`,
			status:  wire.AgentQuotaStatusUnavailable, code: "quota_not_returned"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := &grokScript{lines: make(chan []byte, 4), billing: tc.billing}
			original := grokQuotaOpen
			grokQuotaOpen = func(context.Context, string, []string) (quotaTransport, error) { return script, nil }
			t.Cleanup(func() { grokQuotaOpen = original })
			got := defaultAgentQuotaProviders()["grok"].Probe(t.Context(), AgentSpec{Bin: "grok"})
			if fmt.Sprint(script.sent) != fmt.Sprint([]string{"initialize", grokQuotaMethod}) {
				t.Fatalf("RPC 顺序 %v", script.sent)
			}
			if got.status != tc.status || got.errorCode != tc.code {
				t.Fatalf("status=%s code=%s，want %s %s", got.status, got.errorCode, tc.status, tc.code)
			}
			if tc.status != wire.AgentQuotaStatusOK {
				if len(got.buckets) != 0 || len(got.balances) != 0 {
					t.Fatalf("失败不该带读数：%+v", got)
				}
				return
			}
			if len(got.buckets) != 1 || got.buckets[0].ID != "grok_credits" || got.buckets[0].Name != tc.tier || len(got.buckets[0].Windows) != 1 {
				t.Fatalf("额度桶 %+v", got.buckets)
			}
			w := got.buckets[0].Windows[0]
			if w.UsedPercent != tc.used || w.Source != tc.source || w.WindowDurationMins != tc.minutes || w.ResetsAt != tc.resets {
				t.Fatalf("窗口 %+v", w)
			}
			if tc.balance == "" && len(got.balances) != 0 || tc.balance != "" && (len(got.balances) != 1 || got.balances[0] != wire.AgentQuotaBalance{Currency: "USD", Amount: tc.balance}) {
				t.Fatalf("余额 %+v", got.balances)
			}
		})
	}
}
