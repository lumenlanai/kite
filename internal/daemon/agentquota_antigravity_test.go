package daemon

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func TestAntigravityQuotaFromUsage(t *testing.T) {
	const vendor = "antigravity"
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	original := agentRows[vendor]
	row := original
	row.account.quotaManualOnly = false
	row.account.quotaProcessEnv = []string{"KITE_ACP_FAKE_ENTRY", "KITE_ACP_FAKE_USAGE", "KITE_ACP_FAKE_USAGE_RC"}
	agentRows[vendor] = row
	t.Cleanup(func() { agentRows[vendor] = original })
	t.Setenv("KITE_ACP_FAKE_ENTRY", "main")
	t.Setenv("KITE_ACP_FAKE_USAGE", "testdata/agy_usage/1.5.25.txt")
	t.Setenv("KITE_ACP_FAKE_USAGE_RC", "0")
	service := newAgentQuotaService(&Config{AgentBins: map[string]AgentSpec{vendor: {Bin: self}}})
	now := time.Now()
	service.now = func() time.Time { return now }
	req := wire.AgentQuotaRequest{Vendor: vendor}
	got := service.get(t.Context(), req)
	if got.Status != wire.AgentQuotaStatusOK || len(got.Buckets) != 2 ||
		got.Buckets[0].Name != "Gemini Models" || got.Buckets[1].Name != "Claude and GPT models" {
		t.Fatalf("unexpected usage response: %+v", got)
	}
	if len(got.Buckets[0].Windows) != 2 || len(got.Buckets[1].Windows) != 2 {
		t.Fatalf("usage windows = %+v", got.Buckets)
	}
	weekly := got.Buckets[1].Windows[0]
	wantReset := time.Date(2026, 12, 10, 8, 10, 58, 0, time.UTC).Unix()
	if weekly.UsedPercent != 2 || weekly.WindowDurationMins != 10080 || weekly.ResetsAt != wantReset {
		t.Fatalf("weekly usage = %+v", weekly)
	}
	if got.Buckets[0].Windows[0].ResetsAt != 0 || got.Buckets[0].Windows[1].ResetsAt != 0 || got.Buckets[1].Windows[1].ResetsAt != 0 {
		t.Fatalf("100%% or epoch reset times were reported: %+v", got.Buckets)
	}
	badSample := filepath.Join(t.TempDir(), "bad.txt")
	if err := os.WriteFile(badSample, []byte("Gemini Models\tWeekly Limit Remaining\t100%\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KITE_ACP_FAKE_USAGE", badSample)
	if cached := service.get(t.Context(), req); !cached.Cached || cached.Status != wire.AgentQuotaStatusOK {
		t.Fatalf("automatic read within five minutes missed cache: %+v", cached)
	}
	now = now.Add(5 * time.Minute)
	if failed := service.get(t.Context(), req); failed.Status != wire.AgentQuotaStatusUnavailable || failed.ErrorCode != "usage_parse_failed" {
		t.Fatalf("malformed usage = %+v", failed)
	}
	row.account.quotaManualOnly = true
	agentRows[vendor] = row
	manual := newAgentQuotaService(service.cfg)
	t.Setenv("KITE_ACP_FAKE_USAGE", "testdata/agy_usage/1.5.25.txt")
	req.Force = true
	if cached := manual.get(t.Context(), req); cached.Status != wire.AgentQuotaStatusUnavailable || cached.ErrorCode != "refresh_on_request" {
		t.Fatalf("automatic read in manual mode = %+v", cached)
	}
	req.Trigger = "user"
	if refreshed := manual.get(t.Context(), req); refreshed.Status != wire.AgentQuotaStatusOK || refreshed.Cached {
		t.Fatalf("manual refresh = %+v", refreshed)
	}
}
