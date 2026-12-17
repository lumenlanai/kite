package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/updatepolicy"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/lib/release"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

// upgrade_waiting.go —— 升级饥饿：一直有会话在跑的机器按「空下来再更新」可能永远等不到空窗
// （协调者常驻的 Linux 停在 两天，新能力一直到不了）。不替用户结束会话；等待超过
// upgradeWaitingNoticeAfter 后，主动告诉用户一次，指向机群里已有的「现在更新」（会在更新后接回支持接续的对话）。

var upgradeWaitingNoticeAfter = updatepolicy.BusyNotice

// TypeUpgradeWaiting 是「有一台机器在等更新」的站内通知类型。
const TypeUpgradeWaiting = "machine.upgrade_waiting"

// upgradeWaitingRenotifyAfter：同一台机器两次提醒之间至少隔这么久（目标版本按天多次更新时不至于每发一版就提醒一次）。
var upgradeWaitingRenotifyAfter = updatepolicy.Renotify

// upgradeWaitRecord 是一台机器的等待记录。
type upgradeWaitRecord struct {
	Since          time.Time
	NotifiedTarget string
	NotifiedAt     time.Time
	State          string
	StateSince     time.Time
	IdleSince      time.Time
	ScheduledBy    string
	ScheduledUntil time.Time
	ScheduleMode   string
	ScheduleRunID  string
}

func validUpgradeWaitingState(state string) bool {
	switch state {
	case "", "ready", "busy", "idle", "scheduled", "installing", "unavailable":
		return true
	}
	return false
}

// upgradeWaitingTracker 记每台机器从什么时候起「落后于目标版本、且有会话在跑」。 起落库
// （machine_upgrade_waiting），relay 重启不清零；跨目标版本连续计（发了新版本，它仍是同一段没更新上的日子）；
// 只在这台机器追上目标版本时清掉。离线、此刻没会话在跑、版本未知都不改记录——没会话在跑时 relay 会按排空规则
// 给它更新，更新上了自然清掉；没更新上，那段日子也还算在等。
type upgradeWaitingTracker struct {
	mu             sync.Mutex
	db             *sql.DB
	rows           map[string]upgradeWaitRecord // machineID → 记录
	lastRuns       map[string]MachineUpdateRunSummary
	reasonMu       sync.Mutex
	reasonWriteMu  sync.Mutex
	reasonWake     chan struct{}
	reasons        map[string]*updateWaitReasons
	pendingReasons map[string]*updateWaitReasons
	pendingNotices map[string]notify.EmitInput
}

func (u *upgradeWaitingTracker) schedule(machineID string) upgradeWaitRecord {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.rows[machineID]
}

func (u *upgradeWaitingTracker) load(ctx context.Context) error {
	if u.db == nil {
		return nil
	}
	rows, err := u.db.QueryContext(ctx, `SELECT machine_id, since, notified_target, notified_at, state, state_since, scheduled_by, scheduled_until, schedule_run_id, wait_reasons, last_wait_reasons, COALESCE((SELECT mode FROM machine_update_runs WHERE run_id=machine_upgrade_waiting.schedule_run_id),'') FROM machine_upgrade_waiting`)
	if err != nil {
		return err
	}
	defer rows.Close()
	loaded := map[string]upgradeWaitRecord{}
	reasons := map[string]*updateWaitReasons{}
	for rows.Next() {
		var id, target string
		var since time.Time
		var notified, stateSince, scheduledUntil sql.NullTime
		var state, scheduledBy, runID, mode string
		var currentReasons, lastReasons []byte
		if err := rows.Scan(&id, &since, &target, &notified, &state, &stateSince, &scheduledBy, &scheduledUntil, &runID, &currentReasons, &lastReasons, &mode); err != nil {
			return err
		}
		if len(currentReasons) > 0 || len(lastReasons) > 0 {
			loaded := &updateWaitReasons{}
			if len(currentReasons) > 0 {
				if err := json.Unmarshal(currentReasons, &loaded.current); err != nil {
					return fmt.Errorf("machine %s wait reasons: %w", id, err)
				}
			}
			if len(lastReasons) > 0 {
				if err := json.Unmarshal(lastReasons, &loaded.last); err != nil {
					return fmt.Errorf("machine %s last wait reasons: %w", id, err)
				}
			}
			reasons[id] = loaded
		}
		if !validUpgradeWaitingState(state) {
			return fmt.Errorf("invalid machine update state %q for %s", state, id)
		}
		loaded[id] = upgradeWaitRecord{Since: since.UTC(), NotifiedTarget: target, NotifiedAt: notified.Time.UTC(), State: state, StateSince: stateSince.Time.UTC(), ScheduledBy: scheduledBy, ScheduledUntil: scheduledUntil.Time.UTC(), ScheduleRunID: runID, ScheduleMode: mode}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	u.mu.Lock()
	u.rows = loaded
	u.mu.Unlock()
	u.reasonMu.Lock()
	u.reasons = reasons
	u.reasonMu.Unlock()
	return nil
}

func (u *upgradeWaitingTracker) storeUpdateWaitReasons(ctx context.Context, machineID string, now time.Time) error {
	u.reasonWriteMu.Lock()
	defer u.reasonWriteMu.Unlock()
	u.reasonMu.Lock()
	state := u.pendingReasons[machineID]
	u.reasonMu.Unlock()
	if state == nil {
		return nil
	}
	reasons := state.current
	if reasons == nil {
		reasons = []wire.UpdateWaitReason{}
	}
	current, err := json.Marshal(reasons)
	if err != nil {
		return err
	}
	last, err := json.Marshal(state.last)
	if err != nil {
		return err
	}
	write, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err = u.db.ExecContext(write, `INSERT INTO machine_upgrade_waiting
		(machine_id,since,updated_at,wait_reasons,last_wait_reasons) VALUES (?,?,?,?,?)
		ON DUPLICATE KEY UPDATE wait_reasons=?,last_wait_reasons=?`,
		machineID, now.UTC(), now.UTC(), string(current), string(last), string(current), string(last))
	if err != nil {
		return err
	}
	u.reasonMu.Lock()
	if u.pendingReasons[machineID] == state {
		delete(u.pendingReasons, machineID)
	}
	u.reasonMu.Unlock()
	return nil
}

// errUpgradeObserveStale 表示观察来自已被替换的连接，什么都没写。
var errUpgradeObserveStale = errors.New("upgrade observation from replaced connection")

// observe 记一次观察：waiting=有更新在等、在线、有会话在跑；current=在线且已是目标版本。返回等待起点。
// admit 是来源连接的代次核对：在取得写锁之后、任何写之前执行，不通过就返回 errUpgradeObserveStale。
func (u *upgradeWaitingTracker) observe(ctx context.Context, machineID string, waiting, current bool, now time.Time, admit ...func() bool) (time.Time, bool, error) {
	if current {
		u.reasonWriteMu.Lock()
		defer u.reasonWriteMu.Unlock()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, ok := range admit {
		if !ok() {
			return time.Time{}, false, errUpgradeObserveStale
		}
	}
	if u.rows == nil {
		u.rows = map[string]upgradeWaitRecord{}
	}
	rec, ok := u.rows[machineID]
	switch {
	case current:
		if rec.ScheduleRunID != "" {
			return time.Time{}, false, nil
		}
		u.reasonMu.Lock()
		_, hasReasons := u.reasons[machineID]
		u.reasonMu.Unlock()
		if !ok && !hasReasons {
			return time.Time{}, false, nil
		}
		if u.db != nil {
			if _, err := u.db.ExecContext(ctx, `DELETE FROM machine_upgrade_waiting WHERE machine_id=?`, machineID); err != nil {
				return time.Time{}, false, err
			}
		}
		u.reasonMu.Lock()
		delete(u.reasons, machineID)
		delete(u.pendingReasons, machineID)
		u.reasonMu.Unlock()
		delete(u.rows, machineID)
		return time.Time{}, false, nil
	case waiting && !ok:
		rec = upgradeWaitRecord{Since: now.UTC()}
		if u.db != nil {
			// INSERT IGNORE：另一个实例已经记下的起点更早，以库里的为准。
			if _, err := u.db.ExecContext(ctx, `INSERT IGNORE INTO machine_upgrade_waiting (machine_id, since, updated_at) VALUES (?,?,?)`, machineID, rec.Since, now.UTC()); err != nil {
				return time.Time{}, false, err
			}
			var since time.Time
			var notified, stateSince, scheduledUntil sql.NullTime
			var target, state, scheduledBy, runID string
			if err := u.db.QueryRowContext(ctx, `SELECT since, notified_target, notified_at, state, state_since, scheduled_by, scheduled_until, schedule_run_id FROM machine_upgrade_waiting WHERE machine_id=?`, machineID).Scan(&since, &target, &notified, &state, &stateSince, &scheduledBy, &scheduledUntil, &runID); err != nil {
				return time.Time{}, false, err
			}
			if !validUpgradeWaitingState(state) {
				return time.Time{}, false, fmt.Errorf("invalid machine update state %q for %s", state, machineID)
			}
			rec = upgradeWaitRecord{Since: since.UTC(), NotifiedTarget: target, NotifiedAt: notified.Time.UTC(), State: state, StateSince: stateSince.Time.UTC(), ScheduledBy: scheduledBy, ScheduledUntil: scheduledUntil.Time.UTC(), ScheduleRunID: runID}
		}
		u.rows[machineID] = rec
		return rec.Since, true, nil
	}
	return rec.Since, ok && waiting, nil
}

func (u *upgradeWaitingTracker) sinceOf(machineID, target string) (time.Time, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	rec, ok := u.rows[machineID]
	if !ok || target == "" {
		return time.Time{}, false
	}
	return rec.Since, true
}

// shouldNotify：同一目标版本只提醒一次；同一台机器两次提醒至少隔 upgradeWaitingRenotifyAfter。
func (u *upgradeWaitingTracker) shouldNotify(machineID, target string, now time.Time) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	rec, ok := u.rows[machineID]
	if !ok || rec.NotifiedTarget == target {
		return false
	}
	return rec.NotifiedAt.IsZero() || now.Sub(rec.NotifiedAt) >= upgradeWaitingRenotifyAfter
}

func (u *upgradeWaitingTracker) markNotified(ctx context.Context, machineID, target string, now time.Time) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	rec, ok := u.rows[machineID]
	if !ok {
		return nil
	}
	if u.db != nil {
		if _, err := u.db.ExecContext(ctx, `UPDATE machine_upgrade_waiting SET notified_target=?, notified_at=?, updated_at=? WHERE machine_id=?`, target, now.UTC(), now.UTC(), machineID); err != nil {
			return err
		}
	}
	rec.NotifiedTarget, rec.NotifiedAt = target, now.UTC()
	u.rows[machineID] = rec
	return nil
}

// upgradeCurrent：在线、版本已知、且已是目标版本——这台机器不再等更新。
func (a *App) upgradeCurrent(m *Machine) bool {
	if m == nil || !m.Online || m.DaemonVersion == "" {
		return false
	}
	target := a.manualTargetFor(m.ID)
	if target == "" {
		return false
	}
	need, err := machineNeedsUpgrade(m, target)
	// The current connection's own version wins over a replaced connection's late write.
	if conn, online := a.hub.DaemonConn(m.ID); online && conn.upgradeVersion != "" {
		need, err = release.NeedsUpgrade(release.Baseline(conn.upgradeVersion), conn.upgradeBuildID, target)
	}
	return err == nil && !need
}

// checkUpgradeWaiting 扫一遍机群：有更新在等、且一直有会话在跑超过阈值的在线机器，给主人发提醒
// （同一目标版本只发一次，同一台机器 24 小时内最多一次）。
func (a *App) checkUpgradeWaiting(ctx context.Context, now time.Time) {
	for _, m := range a.registry.List() {
		a.cancelTimedOutUpgrade(ctx, m.ID, now)
		a.expireScheduledUpgrade(ctx, m, now)
		mm := m
		target := a.manualPendingTargetFor(&mm)
		since, waiting, err := a.upgradeWaiting.observe(ctx, m.ID, a.machineWaiting(m, target), a.upgradeCurrent(&mm), now)
		if err != nil {
			a.log.Warn("机器等更新：记录等待起点失败", zap.String("machine", m.ID), zap.Error(err))
			continue
		}
		state, stateSince, idleCount, workingCount, _, err := a.updateWaitingState(ctx, m, now)
		if err != nil {
			a.log.Warn("机器等更新：记录状态失败", zap.String("machine", m.ID), zap.Error(err))
			continue
		}
		due := state == "idle" && !stateSince.IsZero() && now.Sub(stateSince) >= fleetUpdatePolicy.IdleNotice || (state == "busy" || state == "idle") && now.Sub(since) >= upgradeWaitingNoticeAfter
		if !a.releaseHooks().RolloutOpen() || !waiting || !due || !a.notifyEnabled() || !a.upgradeWaiting.shouldNotify(m.ID, target, now) {
			continue
		}
		owner, owned, err := lookupMachineOwner(a.authn, m.ID)
		if err != nil || !owned || owner == "" || isDevEscapeActor(owner) {
			continue
		}
		name := strings.TrimSpace(m.DisplayName)
		if name == "" {
			name = m.Hostname
		}
		title := "有一台电脑在等更新"
		var body string
		if state == "idle" && now.Sub(stateSince) >= fleetUpdatePolicy.IdleNotice {
			body = fmt.Sprintf("「%s」有新版本 %s。上面开着的 %d 个对话都没有在工作，开着的对话会挡住自动更新。可以在设备页安装，支持接着聊的对话会在更新后接回。", name, target, idleCount)
		} else {
			body = fmt.Sprintf("「%s」有新版本 %s，上面的对话一直在工作，已经等了 %d 小时。可以在设备页选择空闲时安装。", name, target, int(now.Sub(since).Hours()))
		}
		_, inserted, err := a.notify.Emit(ctx, notify.EmitInput{
			AccountID: owner,
			Type:      TypeUpgradeWaiting,
			Category:  notify.CategorySession,
			Title:     title,
			Body:      body,
			Payload:   jsonx.Must(map[string]any{"machineId": m.ID, "machineLabel": name, "targetVersion": target, "runningSessions": workingCount, "waitingSince": since.UTC()}),
			DedupeKey: "kite:upgrade-waiting:" + m.ID + ":" + target,
		})
		if err != nil {
			a.log.Warn("通知：机器等更新提醒投递失败", zap.String("machine", m.ID), zap.Error(err))
			continue
		}
		if err := a.upgradeWaiting.markNotified(ctx, m.ID, target, now); err != nil {
			a.log.Warn("机器等更新：记录已提醒失败", zap.String("machine", m.ID), zap.Error(err))
		}
		if inserted {
			a.audit.Log(AuditEntry{Kind: AuditDaemonUpgrade, MachineID: m.ID, Actor: owner, Result: "waiting_notice", Detail: "target=" + target})
		}
	}
}

func (a *App) runUpgradeWaiting(ctx context.Context) {
	go a.writeUpdateWaitReasons(ctx)
	a.startSBJob(ctx, "sb.machine.upgrade", nil)
}
