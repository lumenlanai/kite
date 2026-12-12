package updatepolicy

import (
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func TestUpdatePolicyInvariants(t *testing.T) {
	if err := Defaults().Validate(); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, want  string
		breakPolicy func(*Timing)
	}{
		{"heartbeat", "invariant 1", func(p *Timing) { p.Stability = 30 * time.Second }},
		{"notices", "invariant 2", func(p *Timing) { p.IdleNotice = p.BusyNotice }},
		{"install", "invariant 3", func(p *Timing) { p.InstallTimeout = p.MaxSpread + p.DownloadTimeout + p.ForcedGrace }},
		{"resume", "invariant 4", func(p *Timing) { p.ResumeTTL = 20 * time.Minute }},
		{"window", "invariant 5", func(p *Timing) { p.ScheduleWindow = 24 * time.Hour }},
		{"window cooldown", "invariant 8a", func(p *Timing) { p.WindowCooldown = p.WindowLength }},
		{"window install deadline", "invariant 8b", func(p *Timing) { p.WindowLength = p.InstallTimeout - UpgradeShutdownForceGrace }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := Defaults()
			tc.breakPolicy(&p)
			if err := p.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %s, got %v", tc.want, err)
			}
		})
	}
	p := Defaults()
	p.ConfirmationTTL = 10 * time.Minute
	if err := p.Validate(); err != nil {
		t.Fatalf("K < S is not required: %v", err)
	}
	// I7：关停截止点早于 ForcedGrace；兜底健康判据长于 daemon 健康窗口；名单寿命 ≥ 恢复 TTL。
	if wire.UpgradeShutdownCloseLimit+10*time.Second >= Defaults().ForcedGrace || UpgradeHealthBackstop <= 60*time.Second || UpgradeShutdownListTTL < Defaults().ResumeTTL {
		t.Fatal("I7 violated: shutdown/health/list timing")
	}
}

func TestReservedAutoIdleOptionDefaultsOff(t *testing.T) {
	if Defaults().AutoWhenIdleResumable {
		t.Fatal("reserved option must default off")
	}
	t.Setenv("KITE_RELAY_UPDATE_AUTO_WHEN_IDLE_RESUMABLE", "true")
	p, err := Load()
	if err != nil || !p.AutoWhenIdleResumable {
		t.Fatalf("reserved option: %+v %v", p, err)
	}
}
