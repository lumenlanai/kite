package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/wire"
)

var botEventKinds = map[string]string{
	"group_mention":    "",
	"session_waiting":  sessiontools.EventSessionWaiting,
	"session_ended":    sessiontools.EventSessionEnded,
	"review_requested": sessiontools.EventSubmissionRequested,
	"ci_failed":        sessiontools.EventLaneCI,
	"session_stalled":  sessiontools.EventSessionStalledByModel,
}

type botEventDetail struct {
	TaskID     string `json:"taskId"`
	LaneKey    string `json:"laneKey"`
	Conclusion string `json:"conclusion"`
}

func botEventMatches(trigger wire.BotTrigger, event AgentEvent) bool {
	if trigger.Kind != "event" || event.Kind == "" || botEventKinds[trigger.Event] != event.Kind {
		return false
	}
	var detail botEventDetail
	if trigger.TaskID != "" || trigger.Event == "ci_failed" {
		if json.Unmarshal(event.Payload, &detail) != nil {
			return false
		}
	}
	return (trigger.TaskID == "" || trigger.TaskID == detail.TaskID) &&
		(trigger.Event != "ci_failed" || detail.Conclusion == "failure" || detail.Conclusion == "cancelled")
}

func (a *App) consumeEvents(ctx context.Context, _ time.Time) error {
	var after string
	for {
		owners, err := a.bots.eventOwners(ctx, after)
		if err != nil || len(owners) == 0 {
			return err
		}
		for _, owner := range owners {
			if err := a.consumeBotEvents(ctx, owner); err != nil {
				return err
			}
			after = owner
		}
	}
}

func scanBotOwner(row rowScanner) (string, error) {
	var owner string
	err := row.Scan(&owner)
	return owner, err
}

func (s *botStore) eventOwners(ctx context.Context, after string) ([]string, error) {
	if s.db != nil {
		return groupSQLRows(s.db, ctx, scanBotOwner, "SELECT DISTINCT owner FROM kite_bots WHERE has_event=1 AND owner>? AND deleted_at IS NULL ORDER BY owner LIMIT ?", after, botTickBatch)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := make(map[string]bool)
	var owners []string
	for _, bot := range s.bots {
		if bot.Owner > after && bot.DeletedAt == nil && botHasEvent(bot.Triggers) && !seen[bot.Owner] {
			owners = append(owners, bot.Owner)
			seen[bot.Owner] = true
		}
	}
	slices.Sort(owners)
	return owners[:min(len(owners), botTickBatch)], nil
}

func (s *botStore) eventCursor(ctx context.Context, owner string) (uint64, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.eventCursors[owner], nil
	}
	var cursor uint64
	err := s.db.QueryRowContext(ctx, "SELECT cursor_id FROM kite_bot_event_cursors WHERE owner=?", owner).Scan(&cursor)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return cursor, err
}

func (a *App) consumeBotEvents(ctx context.Context, owner string) error {
	if a.agentEvents == nil {
		return nil
	}
	cursor, err := a.bots.eventCursor(ctx, owner)
	if err != nil {
		return err
	}
	events, err := a.readBotEvents(ctx, owner, cursor, botTickBatch)
	if err != nil || len(events) == 0 {
		return err
	}
	rows, err := a.bots.list(ctx, owner)
	if err != nil {
		return err
	}
	online := make(map[string]bool, len(rows))
	for _, row := range rows {
		online[row.MachineID] = a.botMachineOnline(owner, row.MachineID)
	}
	var created []botRunRow
	now := a.botNow()
	err = a.bots.transaction(ctx, nil, func(tx *sql.Tx) error {
		current := a.bots.eventCursors[owner]
		if tx != nil {
			if _, err := tx.ExecContext(ctx, "INSERT IGNORE INTO kite_bot_event_cursors (owner,cursor_id,updated_at) VALUES (?,0,?)", owner, now); err != nil {
				return err
			}
			if err := tx.QueryRowContext(ctx, "SELECT cursor_id FROM kite_bot_event_cursors WHERE owner=? FOR UPDATE", owner).Scan(&current); err != nil {
				return err
			}
		}
		if current != cursor {
			return nil
		}
		for _, row := range rows {
			if !botHasEvent(row.Triggers) {
				continue
			}
			bot, err := a.bots.bot(ctx, tx, owner, row.BotID, false)
			if errors.Is(err, errBotNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if bot.State != "enabled" || bot.MachineID != row.MachineID {
				continue
			}
			if cursor != 0 && events[0].Cursor > cursor+1 {
				missed := botNewRun(now, "event", "ev:gap:"+strconv.FormatUint(events[0].Cursor, 10))
				missed.State, missed.Reason = "missed", "server_paused"
				run, inserted, err := a.bots.insertRunLocked(ctx, tx, &bot, missed)
				if err != nil {
					return err
				}
				if inserted {
					created = append(created, run)
				}
			}
			for _, event := range events {
				if event.CreatedAt.Before(bot.CreatedAt) {
					continue
				}
				for _, trigger := range bot.Triggers {
					if !botEventMatches(trigger, event) {
						continue
					}
					run := botNewRun(now, "event", "ev:"+strconv.FormatUint(event.Cursor, 10))
					run.Event, run.SourceRef = trigger.Event, event.SessionID
					if trigger.Event == "ci_failed" {
						var detail botEventDetail
						_ = json.Unmarshal(event.Payload, &detail)
						run.SourceRef = detail.TaskID + ":" + detail.LaneKey
					}
					if !online[bot.MachineID] {
						run.State, run.Reason = "missed", "machine_offline"
					}
					run, inserted, err := a.bots.insertRunLocked(ctx, tx, &bot, run)
					if err != nil {
						return err
					}
					if inserted {
						created = append(created, run)
					}
				}
			}
			if err := a.bots.saveBot(ctx, tx, bot); err != nil {
				return err
			}
		}
		last := events[len(events)-1].Cursor
		if tx == nil {
			a.bots.eventCursors[owner] = last
			return nil
		}
		_, err := tx.ExecContext(ctx, "UPDATE kite_bot_event_cursors SET cursor_id=?,updated_at=? WHERE owner=?", last, now, owner)
		return err
	})
	if err != nil {
		return err
	}
	for _, run := range created {
		a.botRunChanged(run)
		if run.State == "missed" {
			a.botNotice(ctx, "bot.missed", run, a.botReasonText(run.Owner, run.Reason))
		}
	}
	return nil
}

func (a *App) readBotEvents(ctx context.Context, owner string, cursor uint64, limit int) ([]AgentEvent, error) {
	ctx = dbpolicy.WithCrossCut(ctx, "bot_events.go", dbpolicy.CrossKind("read"))
	return a.agentEvents.ListAgentEvents(ctx, owner, cursor, limit)
}
