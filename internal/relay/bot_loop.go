package relay

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

const (
	botLateWindow    = 10 * time.Minute
	botCatchUpWindow = 12 * time.Hour
	botTickBatch     = 50
)

func init() {
	registerScheduleBound("gr", func(a *App) (schedule.Spec, schedule.RunFunc) {
		return botsSpec(), schedule.RunWork(a.botsTick)
	}, func(a *App, handle *schedule.Handle) { a.botWake.Store(handle) })
}

func botsSpec() schedule.Spec {
	return schedule.Spec{Name: "gr.bots.tick", Every: 15 * time.Second, FixedInterval: true, Scope: schedule.Global}
}

func botsEnabled() bool {
	return envBool("KITE_BOTS_ENABLED", true)
}

// botsEnabled 是核心判断自动化是否可用的统一入口：环境变量允许，且这一版没有声明 DisableBots。
func (a *App) botsEnabled() bool {
	return botsEnabled() && !a.caps.DisableBots
}

func (a *App) wakeBots() {
	if handle := a.botWake.Load(); handle != nil {
		handle.Kick()
	}
}

func (a *App) botNow() time.Time {
	now := time.Now
	if a.botClock != nil {
		now = a.botClock
	}
	return now().UTC().Truncate(time.Millisecond)
}

func (a *App) botMachineOnline(owner, machine string) bool {
	row, ok := a.registry.Get(machine)
	return ok && row.Online && a.ownsMachine(owner, machine)
}

func botMachineAgent(m Machine, name string) *wire.AgentAutomationCap {
	for _, agent := range m.ReportedAgents {
		if (agent.Name == name || agent.Vendor == name) && agent.Caps != nil && agent.Caps.Automation != nil {
			return agent.Caps.Automation
		}
	}
	return nil
}

func botMachineAgentWrite(m Machine, name string) *wire.AgentAutomationWriteCap {
	for _, agent := range m.ReportedAgents {
		if (agent.Name == name || agent.Vendor == name) && agent.Caps != nil && agent.Caps.AutomationWrite != nil {
			return agent.Caps.AutomationWrite
		}
	}
	return nil
}

// botCapFor 给出这次运行用的能力与权限档：任务要改文件而这台电脑做不到（版本旧）时按只看跑。
// compat: see T-35 in transitions.md
func botCapFor(m Machine, agent, files string) (*wire.AgentAutomationCap, string) {
	if files == wire.BotFilesWrite {
		if write := botMachineAgentWrite(m, agent); write != nil && write.Cap != nil {
			return write.Cap, wire.BotFilesWrite
		}
	}
	return botMachineAgent(m, agent), wire.BotFilesReadOnly
}

func botNewRun(now time.Time, source, key string) botRunRow {
	return botRunRow{
		BotRunView: wire.BotRunView{RunID: groupIDWithPrefix("br_"), State: "queued", Source: source,
			Attempt: 1, MaxAttempts: 3, Carrier: "oneshot", CreatedAt: now},
		SlotKey: key, UpdatedAt: now,
	}
}

func (s *botStore) selectBots(ctx context.Context, filter string, args []any, limit int, match func(botRow) bool) ([]botRow, error) {
	if s.db != nil {
		return groupSQLRows(s.db, ctx, scanBot, "SELECT "+botColumns+
			" FROM kite_bots WHERE deleted_at IS NULL AND "+filter+" ORDER BY next_due_at,bot_id LIMIT ?", append(args, limit)...)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := make([]botRow, 0)
	for _, row := range s.bots {
		if row.DeletedAt == nil && match(row) {
			rows = append(rows, row)
		}
	}
	slices.SortFunc(rows, func(a, b botRow) int {
		var x, y time.Time
		if a.NextAt != nil {
			x = *a.NextAt
		}
		if b.NextAt != nil {
			y = *b.NextAt
		}
		if order := x.Compare(y); order != 0 {
			return order
		}
		return strings.Compare(a.BotID, b.BotID)
	})
	return rows[:min(limit, len(rows))], nil
}

func (s *botStore) claimDue(ctx context.Context, now time.Time, limit int, online func(string, string) bool) ([]botRunRow, error) {
	rows, err := s.selectBots(ctx, "state='enabled' AND next_due_at<=?", []any{now}, limit, func(b botRow) bool {
		return b.State == "enabled" && b.NextAt != nil && !b.NextAt.After(now)
	})
	if err != nil {
		return nil, err
	}
	var runs []botRunRow
	for _, candidate := range rows {
		var created bool
		var run botRunRow
		isOnline := online(candidate.Owner, candidate.MachineID)
		err := s.transaction(ctx, nil, func(tx *sql.Tx) error {
			b, err := s.bot(ctx, tx, candidate.Owner, candidate.BotID, false)
			if err != nil {
				return err
			}
			if b.State != "enabled" || b.NextAt == nil || b.NextAt.After(now) || b.MachineID != candidate.MachineID {
				return nil
			}
			z := s.timezones[b.Owner]
			if tx != nil {
				z, err = readAccountTimezone(ctx, tx, b.Owner)
				if err != nil {
					return err
				}
			}
			tz := accountTimezoneLocation(z)
			slot := *b.NextAt
			missed := 0
			for next := slot; !next.IsZero() && next.Before(now.Add(-botLateWindow)); next = nextDue(b.Triggers, tz, next) {
				if missed%256 == 0 && ctx.Err() != nil {
					return ctx.Err()
				}
				slot = next
				missed++
			}
			run = botNewRun(now, "schedule", slotKey(slot))
			run.SlotAt = &slot
			switch {
			case missed > 0:
				run.State, run.Reason, run.MissedCount = "missed", "server_paused", missed
			case !isOnline:
				run.State, run.Reason = "missed", "machine_offline"
			case now.Sub(slot) > 2*time.Minute:
				run.LateMs = now.Sub(slot).Milliseconds()
			}
			if run.State == "missed" && b.Offline == "catch_up" && b.CatchupSlot != "" && b.CatchupSlot != run.SlotKey && b.ActiveRunID == "" {
				oldSlot := b.CatchupSlot
				old, err := s.newestRun(ctx, tx, b, "slot_key=?", []any{oldSlot}, func(r botRunRow) bool { return r.SlotKey == oldSlot })
				if err != nil {
					return err
				}
				if old.RunID != "" {
					old.UpdatedAt = now
					if err := s.saveRun(ctx, tx, old); err != nil {
						return err
					}
				}
			}
			run, created, err = s.insertRunLocked(ctx, tx, &b, run)
			if err != nil {
				return err
			}
			b.NextAt = botTimePointer(nextDue(b.Triggers, tz, slot))
			return s.saveBot(ctx, tx, b)
		})
		if errors.Is(err, errBotNotFound) {
			continue
		}
		if err != nil {
			return runs, err
		}
		if created {
			runs = append(runs, run)
		}
	}
	return runs, nil
}

func (a *App) dueScheduled(ctx context.Context, now time.Time) error {
	runs, err := a.bots.claimDue(ctx, now, botTickBatch, a.botMachineOnline)
	for _, run := range runs {
		a.botRunChanged(run)
		if run.State == "missed" {
			a.botNotice(ctx, "bot.missed", run, a.botReasonText(run.Owner, run.Reason))
			if run.Reason == "server_paused" {
				if b, err := a.bots.get(ctx, run.Owner, run.BotID); err == nil && a.botMachineOnline(b.Owner, b.MachineID) {
					a.botsOnMachineOnline(ctx, b.Owner, b.MachineID)
				}
			}
		}
	}
	return err
}

func (a *App) botsOnMachineOnline(ctx context.Context, owner, machine string) {
	if a.bots == nil || !a.botsEnabled() {
		return
	}
	rows, err := a.bots.selectBots(ctx, "owner=? AND machine_id=? AND catchup_slot IS NOT NULL", []any{owner, machine}, 50, func(b botRow) bool {
		return b.Owner == owner && b.MachineID == machine && b.CatchupSlot != ""
	})
	if err != nil {
		return
	}
	for _, row := range rows {
		var run botRunRow
		var created bool
		err := a.bots.transaction(ctx, nil, func(tx *sql.Tx) error {
			b, err := a.bots.bot(ctx, tx, owner, row.BotID, false)
			if err != nil || b.MachineID != machine || b.CatchupSlot == "" || b.ActiveRunID != "" || b.State != "enabled" {
				return err
			}
			slot := b.CatchupSlot
			missed, err := a.bots.newestRun(ctx, tx, b, "slot_key=?", []any{slot}, func(r botRunRow) bool { return r.SlotKey == slot })
			if err != nil {
				return err
			}
			now := a.botNow()
			at := missed.CreatedAt
			if missed.SlotAt != nil {
				at = *missed.SlotAt
			}
			switch {
			case missed.RunID == "":
			case now.Sub(at) > botCatchUpWindow:
				missed.Reason, missed.UpdatedAt = "missed_too_long", now
				if err := a.bots.saveRun(ctx, tx, missed); err != nil {
					return err
				}
			default:
				run = botNewRun(now, "catch_up", "cu:"+slot)
				run.SlotAt, run.SourceRef = missed.SlotAt, missed.RunID
				run, created, err = a.bots.insertRunLocked(ctx, tx, &b, run)
				if err != nil {
					return err
				}
			}
			b.CatchupSlot = ""
			return a.bots.saveBot(ctx, tx, b)
		})
		if err == nil && created {
			a.botRunChanged(run)
			a.wakeBots()
		}
	}
}

func (s *botStore) work(ctx context.Context, filter string, args []any, match func(botRunRow) bool) ([]botRunRow, error) {
	if s.db != nil {
		return groupSQLRows(s.db, ctx, scanBotRun, "SELECT "+botRunColumns+
			" FROM kite_bot_runs WHERE "+filter+" ORDER BY updated_at,run_id LIMIT ?", append(args, botTickBatch)...)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := make([]botRunRow, 0)
	for _, r := range s.runs {
		if match(r) {
			rows = append(rows, r)
		}
	}
	slices.SortFunc(rows, func(a, b botRunRow) int {
		if order := a.UpdatedAt.Compare(b.UpdatedAt); order != 0 {
			return order
		}
		return strings.Compare(a.RunID, b.RunID)
	})
	return rows[:min(botTickBatch, len(rows))], nil
}

func (a *App) botsTick(ctx context.Context) {
	if a.bots == nil || !a.botsEnabled() {
		return
	}
	if a.botLeaderEpoch != nil {
		epoch := a.botLeaderEpoch()
		if a.botRecoveredEpoch != epoch {
			if err := a.botsOnLeaderStart(ctx); err != nil {
				a.log.Warn("automation leader recovery failed", zap.Error(err))
				return
			}
			a.botRecoveredEpoch = epoch
		}
	}
	now := a.botNow()
	for _, step := range []func(context.Context, time.Time) error{
		a.dueScheduled, a.consumeEvents, a.dispatchQueued, a.wakeRetries, a.autoResume, a.reapStale,
	} {
		if err := step(ctx, now); err != nil && !errors.Is(err, context.Canceled) {
			a.log.Warn("automation scheduler step failed", zap.Error(err))
		}
	}
}

func (a *App) autoResume(ctx context.Context, now time.Time) error {
	rows, err := a.bots.selectBots(ctx, "state='paused_limit' AND resume_at<=?", []any{now}, botTickBatch, func(b botRow) bool {
		return b.State == "paused_limit" && b.ResumeAt != nil && !b.ResumeAt.After(now)
	})
	if err != nil {
		return err
	}
	for _, row := range rows {
		tz, err := a.accountTimezone(ctx, row.Owner)
		if err != nil {
			return err
		}
		resumed, err := a.bots.update(ctx, row.Owner, row.BotID, row.Rev, now, func(b *botRow) {
			b.State, b.PauseKind, b.ResumeAt = "enabled", "", nil
			b.NextAt = botTimePointer(nextDue(b.Triggers, tz, now))
		})
		if errors.Is(err, errBotRevConflict) || errors.Is(err, errBotNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		a.botChanged(resumed, "bot.changed")
	}
	return nil
}

func (a *App) botNotice(ctx context.Context, kind string, r botRunRow, body string) (string, bool) {
	if a.notify == nil {
		return "", false
	}
	b, err := a.bots.get(ctx, r.Owner, r.BotID)
	if err != nil {
		return "", false
	}
	dedupe := kind + ":" + r.RunID
	if kind == "bot.result" {
		dedupe = "bot:" + r.RunID
	}
	title := b.Name
	if key := "bot.notify." + strings.TrimPrefix(kind, "bot.") + ".title"; agenttext.T(agenttext.ZH, key, nil) != key {
		title = agenttext.T(a.accountAgentLocale(r.Owner), key, agenttext.P{"name": b.Name})
	}
	n, inserted, err := a.notify.Emit(ctx, notify.EmitInput{
		AccountID: r.Owner, Type: kind, Category: notify.CategorySession, Title: title, Body: body, DedupeKey: dedupe,
		Payload: []byte(botJSON(map[string]string{"botId": r.BotID, "runId": r.RunID})),
	})
	if err != nil || n == nil {
		return "", false
	}
	if !inserted {
		if store, ok := a.notifyStore.(notify.TypeSinceLister); ok {
			recent, _ := store.ListByTypeSince(ctx, r.Owner, kind, r.CreatedAt, 50)
			for _, item := range recent {
				if item.DedupeKey == dedupe {
					return item.ID, true
				}
			}
		}
		return "", true
	}
	return n.ID, true
}
