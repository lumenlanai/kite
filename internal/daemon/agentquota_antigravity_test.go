package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func TestAntigravityQuotaFromUsage(t *testing.T) {
	const vendor = "antigravity"
	if runtime.GOOS == "windows" {
		t.Skip("usage fixture uses a POSIX launcher")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	original := agentRows[vendor]
	row := original
	row.account.quotaReadPolicy = quotaReadCostly
	agentRows[vendor] = row
	t.Cleanup(func() { agentRows[vendor] = original })
	dir := t.TempDir()
	launcher, fixture, trace := filepath.Join(dir, "agy"), filepath.Join(dir, "usage.txt"), filepath.Join(dir, "trace")
	body := fmt.Sprintf("#!/bin/sh\nprintf 'usage\\n' >> %q\nexport KITE_ACP_FAKE_ENTRY=main KITE_ACP_FAKE_MODE=usage KITE_ACP_FAKE_USAGE=%q KITE_ACP_FAKE_USAGE_RC=0\nexec %q \"$@\"\n", trace, fixture, self)
	if err := os.WriteFile(launcher, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	sample, err := os.ReadFile("testdata/agy_usage/1.5.25.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture, sample, 0o600); err != nil {
		t.Fatal(err)
	}
	calls := func(want int) {
		t.Helper()
		raw, err := os.ReadFile(trace)
		if err != nil || strings.Count(string(raw), "\n") != want {
			t.Fatalf("usage calls = %q, want %d: %v", raw, want, err)
		}
	}
	service := newAgentQuotaService(&Config{AgentBins: map[string]AgentSpec{vendor: {Bin: launcher}}})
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
	req.Force = true
	if cached := service.get(t.Context(), req); !cached.Cached || cached.Status != wire.AgentQuotaStatusOK {
		t.Fatalf("automatic read within five minutes missed cache: %+v", cached)
	}
	calls(1)
	req.Trigger = "user"
	if refreshed := service.get(t.Context(), req); refreshed.Cached || refreshed.Status != wire.AgentQuotaStatusOK {
		t.Fatalf("user force = %+v", refreshed)
	}
	calls(2)
	if cached := service.get(t.Context(), req); !cached.Cached {
		t.Fatalf("second user force within cooldown = %+v", cached)
	}
	calls(2)
	if err := os.WriteFile(fixture, []byte("Gemini Models\tWeekly Limit Remaining\t100%\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	req.Trigger = ""
	now = now.Add(5 * time.Minute)
	if failed := service.get(t.Context(), req); failed.Status != wire.AgentQuotaStatusUnavailable || failed.ErrorCode != "usage_parse_failed" {
		t.Fatalf("malformed usage = %+v", failed)
	}
	if failed := service.get(t.Context(), req); !failed.Cached || failed.ErrorCode != "usage_parse_failed" {
		t.Fatalf("failed costly read must be cached: %+v", failed)
	}
	calls(3)
	row.account.quotaReadPolicy = quotaReadManual
	agentRows[vendor] = row
	manual := newAgentQuotaService(service.cfg)
	manual.now = service.now
	if err := os.WriteFile(fixture, sample, 0o600); err != nil {
		t.Fatal(err)
	}
	req.Force = true
	if cached := manual.get(t.Context(), req); cached.Status != wire.AgentQuotaStatusUnavailable || cached.ErrorCode != "refresh_on_request" {
		t.Fatalf("automatic read in manual mode = %+v", cached)
	}
	calls(3)
	req.Trigger = "user"
	if refreshed := manual.get(t.Context(), req); refreshed.Status != wire.AgentQuotaStatusOK || refreshed.Cached {
		t.Fatalf("manual refresh = %+v", refreshed)
	}
	req.Trigger = ""
	now = now.Add(6 * time.Minute)
	if stale := manual.get(t.Context(), req); stale.Status != wire.AgentQuotaStatusUnavailable || !stale.Stale || !stale.HasReading() || stale.ErrorCode != "refresh_on_request" {
		t.Fatalf("manual stale read = %+v", stale)
	}
	now = now.Add(25 * time.Minute)
	if expired := manual.get(t.Context(), req); expired.HasReading() || expired.Stale || expired.ErrorCode != "refresh_on_request" {
		t.Fatalf("manual expired read = %+v", expired)
	}
	calls(4)

	// C5-a: agy 1.5.27 omits the reset timestamp for a full window.
	current, err := os.ReadFile("testdata/agy_usage/1.5.27.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, remaining, _ := strings.Cut(string(current), "\n")
	for _, input := range []struct {
		name, output  string
		geminiWindows int
	}{
		{"1.5.27", string(current), 2},
		{"malformed row", "bad row\n" + remaining, 1},
	} {
		t.Run(input.name, func(t *testing.T) {
			if err := os.WriteFile(fixture, []byte(input.output), 0o600); err != nil {
				t.Fatal(err)
			}
			got := probeAntigravityAgentQuota(t.Context(), AgentSpec{Bin: launcher}, nil)
			if got.status != wire.AgentQuotaStatusOK || len(got.buckets) != 2 ||
				len(got.buckets[0].Windows) != input.geminiWindows || len(got.buckets[1].Windows) != 2 ||
				got.buckets[1].Windows[1].ResetsAt != 0 {
				t.Fatalf("unexpected 1.5.27 reading: %+v", got)
			}
		})
	}
}
