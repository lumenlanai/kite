package relay

import (
	"context"
	"errors"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

// 旧归档补算：现存归档里没有结构化记录的那些，由 relay 用同一个 convproj 包
// 从归档正文补算一份（source=legacy / legacy_text）。进公共调度、声明预算，不自起 ticker。
//
// 限速：公共调度每500ms最多一份，≤2份/秒；单份读取上限沿用64MB。

const historyBackfillBatch = 1

func init() {
	registerScheduleBound("hb", func(a *App) (schedule.Spec, schedule.RunFunc) {
		return schedule.Spec{
				Name:          "history.record.backfill",
				Every:         500 * time.Millisecond,
				FastReason:    "单份限速：每500ms最多一份历史归档，沿用每秒不超过两份的预算",
				Timeout:       30 * time.Second,
				IdleMax:       2 * time.Minute,
				FixedInterval: true,
				Scope:         schedule.Local,
				Budget:        schedule.Budget{Reads: 200, Writes: 200, Tx: 200, RowsWritten: 100},
				Probe:         a.historyBackfillDue,
			}, func(ctx context.Context) (schedule.Outcome, error) {
				n, err := a.runHistoryBackfill(ctx, historyBackfillBatch)
				if err != nil {
					return schedule.Failed, err
				}
				if n == 0 {
					return schedule.Idle, nil
				}
				return schedule.Worked, nil
			}
	}, nil)
}

// historyBackfillDue 只在开关打开、有库、还有没整理过的归档时返回真。
func (a *App) historyBackfillDue(ctx context.Context) (bool, error) {
	if a.cfg == nil || !a.cfg.HistoryBackfillEnable || a.sqlDB() == nil {
		return false, nil
	}
	rs, ok := a.archiveRepo.(archiveRecordStore)
	if !ok {
		return false, nil
	}
	rows, err := rs.ArchivesMissingRecord(ctx, time.Time{}, "", 1)
	if err != nil {
		return false, err
	}
	return len(rows) > 0, nil
}

// runHistoryBackfill 处理一批没整理过的归档行，返回处理条数。
// 扫描位置由进程内游标 (archived_at, id) 记住：单行补算失败只会被跳过，不会永远挡住后面的行；扫到底后从头再来。
func (a *App) runHistoryBackfill(ctx context.Context, limit int) (int, error) {
	if a.cfg == nil || !a.cfg.HistoryBackfillEnable {
		return 0, nil
	}
	rs, ok := a.archiveRepo.(archiveRecordStore)
	if !ok {
		return 0, nil
	}
	rows, err := rs.ArchivesMissingRecord(ctx, a.historyBackfillAt, a.historyBackfillID, limit)
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 && !a.historyBackfillAt.IsZero() {
		a.historyBackfillAt, a.historyBackfillID = time.Time{}, ""
		if rows, err = rs.ArchivesMissingRecord(ctx, time.Time{}, "", limit); err != nil {
			return 0, err
		}
	}
	if len(rows) > 0 {
		a.historyBackfillAt, a.historyBackfillID = rows[len(rows)-1].ArchivedAt, rows[len(rows)-1].ID
	}
	done := 0
	for _, row := range rows {
		if ctx.Err() != nil {
			break
		}
		if a.backfillOneRecord(ctx, row) {
			done++
		}
	}
	return done, nil
}

// backfillOneRecord 补算一份归档并写回状态。失败写 record_state=failed 与原因码，不重试超过 3 次（由下一轮
// 只在 record_state IS NULL 上扫描自然限制：失败会写 failed，不再被捡起）。
func (a *App) backfillOneRecord(ctx context.Context, row SessionArchive) bool {
	rs := a.archiveRepo.(archiveRecordStore)
	err := rs.WithRecordWrite(ctx, row, nil, func(ctx context.Context) error {
		st, found, err := rs.ArchiveRecordState(ctx, row.ID)
		if err != nil {
			return err
		}
		if !found || st.State != "" {
			return nil
		}
		a.backfillOneRecordLocked(context.WithValue(ctx, missingRecordKey{}, true), row)
		return nil
	})
	if errors.Is(err, errFrozenConvRecord) {
		return false
	}
	if err != nil {
		a.log.Warn("补算记录加锁失败", zap.String("archive", row.ID), zap.Error(err))
	}
	return true
}
func (a *App) backfillOneRecordLocked(ctx context.Context, row SessionArchive) {
	rs := a.archiveRepo.(archiveRecordStore)
	if row.StorageStatus == archiveSkippedTooLarge {
		_ = rs.SetArchiveRecord(ctx, row, ArchiveRecordState{State: wire.ConvRecordStateNone, At: time.Now().UTC()})
		return
	}
	fail := func(code string) {
		_ = rs.SetArchiveRecord(ctx, row, ArchiveRecordState{State: wire.ConvRecordStateFailed, Failure: code, At: time.Now().UTC()})
	}
	jsonl, err := a.archiveStore.Get(ctx, row.KeyJSONL)
	if err != nil {
		fail(wire.ConvRecordFailureObjectMissing)
		return
	}
	if len(jsonl) > maxArchiveRawBytesRelay {
		jsonl = jsonl[:maxArchiveRawBytesRelay]
	}
	if len(jsonl) == 0 {
		fail(wire.ConvRecordFailureDecodeFailed)
		return
	}
	_, meta := jsonlToMarkdown(jsonl, row.SessionID, true, len(jsonl))

	rec, ok := a.recordFromLegacyArchive(row, jsonl, meta)
	if !ok {
		fail(wire.ConvRecordFailureSchemaInvalid)
		return
	}
	if !convproj.LegacyArchiveCovers(jsonl, rec.Items) {
		// Ruling C2: compare like source facts, not unlike Messages totals.
		fail(wire.ConvRecordFailureMessageLoss)
		return
	}
	digest, err := a.putSessionRecord(ctx, row, rec)
	if err != nil {
		fail(wire.ConvRecordFailureDecodeFailed)
		return
	}
	if err := rs.SetArchiveRecord(ctx, row, ArchiveRecordState{
		State: wire.ConvRecordStateReady, Source: rec.Source, Version: rec.Version,
		Items: len(rec.Items), Digest: digest, At: time.Now().UTC(),
	}); err != nil {
		a.log.Warn("补算记录写索引失败", zap.String("archive", row.ID), zap.Error(err))
		return
	}
	a.indexRecordText(ctx, row, rec)
}

// recordFromLegacyArchive 把一份归档正文转成记录：Claude 原生先走投影（与 daemon 同一份实现），
// 降级或没有条目时改走宽容解析；其余厂商的归一稿直接走宽容解析。
func (a *App) recordFromLegacyArchive(row SessionArchive, jsonl []byte, meta archiveMeta) (wire.ConvRecord, bool) {
	taskID := ""
	if sess, ok := a.sessions.Get(row.SessionID); ok {
		taskID = sess.TaskID
	}
	startedAt, endedAt := int64(0), row.ArchivedAt.UnixMilli()
	if facts, err := convproj.LegacySourceFacts(jsonl); err != nil || facts.Rows == 0 {
		return wire.ConvRecord{}, false
	}
	var items []wire.ConvItem
	source := wire.ConvRecordSourceLegacy
	if row.Vendor == convproj.VendorClaude {
		p := convproj.New(convproj.Options{SessionID: row.SessionID, Cwd: row.Workspace, Vendor: convproj.VendorClaude})
		lines := archiveLines(jsonl)
		p.FeedBatchNoDefer(lines, endedAt)
		rec := p.Record(convproj.RecordOptions{EndedAt: endedAt})
		if ok, _ := p.Supported(); ok && convproj.LegacyArchiveCovers(jsonl, rec.Items) {
			items = rec.Items
			source = wire.ConvRecordSourceLegacy
		}
	}
	if len(items) == 0 {
		terminal := row.Vendor != convproj.VendorClaude && row.Vendor != convproj.VendorCodex
		items = convproj.LegacyArchiveItems(row.SessionID, row.Vendor, jsonl, terminal)
		if terminal {
			source = wire.ConvRecordSourceLegacyText
		}
	}
	if len(items) == 0 {
		// A valid metadata-only archive has no body; do not invent a text
		// message containing its JSON. It still produces a schema-valid record.
		items = []wire.ConvItem{}
	}
	for _, it := range items {
		if it.At > 0 && (startedAt == 0 || it.At < startedAt) {
			startedAt = it.At
		}
	}
	rec := wire.ConvRecord{
		Schema:      wire.ConvRecordSchema,
		Version:     wire.ConvRecordVersion,
		SessionID:   row.SessionID,
		TaskID:      taskID,
		MachineID:   row.MachineID,
		MachineName: row.MachineName,
		Vendor:      row.Vendor,
		Workspace:   row.Workspace,
		StartedAt:   startedAt,
		EndedAt:     endedAt,
		Source:      source,
		Complete:    true,
		Items:       items,
		LastSeq:     0,
	}
	for i := range rec.Items {
		if rec.Items[i].Seq > rec.LastSeq {
			rec.LastSeq = rec.Items[i].Seq
		}
	}
	rec.Counts = convprojRecordCounts(rec.Items)
	return rec, true
}

// archiveLines 把归档正文切成投影的 Line（偏移按字节累加；投影只用它做配对的位置比较）。
func archiveLines(jsonl []byte) []convproj.Line {
	lines := make([]convproj.Line, 0, 256)
	off := 0
	start := 0
	for i := 0; i <= len(jsonl); i++ {
		if i == len(jsonl) || jsonl[i] == '\n' {
			line := jsonl[start:i]
			if len(strings.TrimSpace(string(line))) > 0 {
				lines = append(lines, convproj.Line{Data: line, Off: int64(off), End: int64(off + len(line))})
			}
			off += len(line) + 1
			start = i + 1
		}
	}
	return lines
}

// convprojRecordCounts 与 convproj.Record 内部同一口径（relay 侧补算要自己数）。
func convprojRecordCounts(items []wire.ConvItem) wire.ConvRecordCounts {
	var c wire.ConvRecordCounts
	for _, it := range items {
		switch it.Kind {
		case wire.ConvKindUser, wire.ConvKindText:
			c.Messages++
		case wire.ConvKindAction:
			c.Actions++
		case wire.ConvKindWaiting:
			if it.WaitKind == wire.ConvWaitQuestion {
				c.Questions++
			}
		}
		c.TextBytes += len(it.Text) + len(it.Prompt) + len(it.Detail) + len(it.Answer)
	}
	return c
}
