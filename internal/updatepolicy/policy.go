// Package updatepolicy defines the relay's fleet update timing contract.
package updatepolicy

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/lumenlanai/kite/wire"
)

const (
	Heartbeat       = 20 * time.Second
	IdleGrace       = 10 * time.Minute
	Stability       = 2 * time.Minute
	IdleNotice      = 30 * time.Minute
	BusyNotice      = 4 * time.Hour
	Renotify        = 24 * time.Hour
	ScheduleWindow  = 23 * time.Hour
	InstallTimeout  = 30 * time.Minute
	MaxSpread       = 300 * time.Second
	ForcedGrace     = 60 * time.Second
	DownloadTimeout = 5 * time.Minute
	ResumeTTL       = InstallTimeout + 5*time.Minute
	DaemonDeferCap  = 24 * time.Hour
	ConfirmationTTL = 5 * time.Minute
	// UpgradeShutdownListTTL 是关机名单的寿命：超过它仍未恢复的记录转 expired，不再恢复。
	UpgradeShutdownListTTL = 24 * time.Hour
	// UpgradeHealthBackstop 是新版已连上、但 healthy 帧丢了时，relay 兜底判断「新版已连稳」的时长。
	UpgradeHealthBackstop     = 90 * time.Second
	UpgradeShutdownForceGrace = 10 * time.Second
	WindowAfter               = 30 * time.Minute
	WindowLength              = 15 * time.Minute
	WindowCooldown            = 2 * time.Hour
	// daemonHealthWindow 是 daemon 自己确认健康的窗口（daemon 侧 upgradeHealthWindow，60s）；兜底必须比它长。
	daemonHealthWindow = 60 * time.Second
)

type Timing struct {
	// Reserved for a future decision; no execution path consumes this option.
	AutoWhenIdleResumable                                                   bool
	Heartbeat, Stability, IdleNotice, BusyNotice, Renotify                  time.Duration
	ScheduleWindow, InstallTimeout, MaxSpread, ForcedGrace, DownloadTimeout time.Duration
	ResumeTTL, DaemonDeferCap, ConfirmationTTL                              time.Duration
	WindowAfter, WindowLength, WindowCooldown                               time.Duration
}

func Defaults() Timing {
	return Timing{Heartbeat: Heartbeat, Stability: Stability, IdleNotice: IdleNotice, BusyNotice: BusyNotice, Renotify: Renotify, ScheduleWindow: ScheduleWindow, InstallTimeout: InstallTimeout, MaxSpread: MaxSpread, ForcedGrace: ForcedGrace, DownloadTimeout: DownloadTimeout, ResumeTTL: ResumeTTL, DaemonDeferCap: DaemonDeferCap, ConfirmationTTL: ConfirmationTTL, WindowAfter: WindowAfter, WindowLength: WindowLength, WindowCooldown: WindowCooldown}
}

// Validate checks the numerical invariants. The relay drain superset is a
// behavioral invariant and must be enforced and tested at the dispatch gate.
func (p Timing) Validate() error {
	switch {
	case p.Heartbeat <= 0 || p.Stability/3 < p.Heartbeat:
		return fmt.Errorf("update policy invariant 1: S >= 3H")
	case !(p.Stability < p.IdleNotice && p.IdleNotice < p.BusyNotice && p.BusyNotice <= p.Renotify):
		return fmt.Errorf("update policy invariant 2: S < P_idle < P_busy <= R")
	case p.DownloadTimeout <= 0 || p.MaxSpread < 0 || p.ForcedGrace < 0 || p.InstallTimeout <= p.MaxSpread || p.DownloadTimeout >= p.InstallTimeout-p.MaxSpread || p.ForcedGrace >= p.InstallTimeout-p.MaxSpread-p.DownloadTimeout:
		return fmt.Errorf("update policy invariant 3: T_install > spread + download + forced grace")
	case p.ResumeTTL <= p.InstallTimeout:
		return fmt.Errorf("update policy invariant 4: L_resume > T_install")
	case p.ScheduleWindow <= 0 || p.DaemonDeferCap <= 0 || p.InstallTimeout >= p.DaemonDeferCap || p.ScheduleWindow >= p.DaemonDeferCap-p.InstallTimeout:
		return fmt.Errorf("update policy invariant 5: W + T_install < C_d")
	case wire.UpgradeShutdownCloseLimit+UpgradeShutdownForceGrace >= p.ForcedGrace:
		return fmt.Errorf("update policy invariant 7a: shutdown close limit + 10s < forced grace")
	case UpgradeHealthBackstop <= daemonHealthWindow:
		return fmt.Errorf("update policy invariant 7b: health backstop > daemon health window")
	case UpgradeShutdownListTTL < p.ResumeTTL:
		return fmt.Errorf("update policy invariant 7c: shutdown list TTL >= resume TTL")
	case p.WindowAfter <= 0 || p.WindowLength <= 0 || p.WindowLength >= p.WindowCooldown:
		return fmt.Errorf("update policy invariant 8a: W_after > 0 and 0 < W_length < W_cooldown")
	case p.WindowLength >= p.InstallTimeout-UpgradeShutdownForceGrace:
		return fmt.Errorf("update policy invariant 8b: W_length + shutdown force grace < T_install")
	case p.ConfirmationTTL <= 0:
		return fmt.Errorf("update policy: confirmation TTL must be positive")
	}
	return nil
}

// Load reads the relay policy overrides. Values use Go duration syntax.
func Load() (Timing, error) {
	p := Defaults()
	fields := []struct {
		name  string
		value *time.Duration
	}{
		{"KITE_RELAY_UPDATE_HEARTBEAT", &p.Heartbeat}, {"KITE_RELAY_UPDATE_STABILITY", &p.Stability},
		{"KITE_RELAY_UPDATE_IDLE_NOTICE", &p.IdleNotice}, {"KITE_RELAY_UPDATE_BUSY_NOTICE", &p.BusyNotice},
		{"KITE_RELAY_UPDATE_RENOTIFY", &p.Renotify}, {"KITE_RELAY_UPDATE_SCHEDULE_WINDOW", &p.ScheduleWindow},
		{"KITE_RELAY_UPDATE_INSTALL_TIMEOUT", &p.InstallTimeout}, {"KITE_RELAY_UPDATE_MAX_SPREAD", &p.MaxSpread},
		{"KITE_RELAY_UPDATE_FORCED_GRACE", &p.ForcedGrace}, {"KITE_RELAY_UPDATE_DOWNLOAD_TIMEOUT", &p.DownloadTimeout},
		{"KITE_RELAY_UPDATE_RESUME_TTL", &p.ResumeTTL}, {"KITE_RELAY_UPDATE_DAEMON_DEFER_CAP", &p.DaemonDeferCap},
		{"KITE_RELAY_UPDATE_CONFIRMATION_TTL", &p.ConfirmationTTL},
		{"KITE_RELAY_UPDATE_WINDOW_AFTER", &p.WindowAfter},
		{"KITE_RELAY_UPDATE_WINDOW_LENGTH", &p.WindowLength},
		{"KITE_RELAY_UPDATE_WINDOW_COOLDOWN", &p.WindowCooldown},
	}
	for _, f := range fields {
		if raw, ok := os.LookupEnv(f.name); ok {
			v, err := time.ParseDuration(raw)
			if err != nil {
				return p, fmt.Errorf("%s: %w", f.name, err)
			}
			*f.value = v
		}
	}
	if raw, ok := os.LookupEnv("KITE_RELAY_UPDATE_AUTO_WHEN_IDLE_RESUMABLE"); ok {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			return p, fmt.Errorf("KITE_RELAY_UPDATE_AUTO_WHEN_IDLE_RESUMABLE: %w", err)
		}
		p.AutoWhenIdleResumable = v
	}
	return p, p.Validate()
}
