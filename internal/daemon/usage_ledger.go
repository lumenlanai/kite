package daemon

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lumenlanai/kite/internal/usageagg"
	"github.com/lumenlanai/kite/wire"
)

const usageLedgerMaxBytes = 512 << 10
const usageLedgerMaxSessions = 64
const usageLedgerRetention = 30 * 24 * time.Hour

// Reserve revision space with each durable snapshot. A crash may lose at most
// one minute of facts, but must never reuse a revision already sent to relay.
const usageRevisionBlock uint64 = 1 << 32

// Cursor is private, in-process metadata. It is decoded before any network send;
// no new field is added to the wire contract. Aggregate and cursor commit together.
type usageReadCursor struct {
	PathHash string `json:"pathHash"`
	Offset   int64  `json:"offset"`
	Partial  bool   `json:"partial,omitempty"`
	Model    string `json:"model,omitempty"` // codex 最近一轮的模型，重启后从游标处接着记
}
type localUsageInput struct {
	wire.SessionUsage
	Cursor *usageReadCursor `json:"_daemonCursor,omitempty"`
}
type usageLedgerRecord struct {
	TouchedAt     time.Time               `json:"touchedAt"`
	ReservedUntil uint64                  `json:"reservedUntil"`
	Rejected      bool                    `json:"rejected,omitempty"`
	SummaryQueued uint64                  `json:"summaryQueued,omitempty"`
	Report        wire.SessionUsageReport `json:"report"`
	Aggregate     json.RawMessage         `json:"aggregate"`
	Cursor        *usageReadCursor        `json:"cursor,omitempty"`
}
type usageLedgerDisk struct {
	Version   int                           `json:"version"`
	MachineID string                        `json:"machineId"`
	Partial   bool                          `json:"partial,omitempty"`
	Records   map[string]*usageLedgerRecord `json:"records"`
}
type usageSentState struct {
	Report   wire.SessionUsageReport
	At       time.Time
	ResyncAt time.Time
}
type daemonUsageState struct {
	commitMu       sync.Mutex
	lastExpiryScan time.Time
	mu             sync.Mutex
	path           string
	disk           usageLedgerDisk
	dirty          bool
	flushedAt      time.Time
	persist        func([]byte) error
	loadErr        error
	sent           map[string]usageSentState
	contexts       map[string]wire.SessionContext
	epochCap       atomic.Bool
	contextCap     atomic.Bool
	summaryCap     atomic.Bool
	modelsCap      atomic.Bool // relay 收按模型分桶与 dsh.projcache / opencode.plugin 两个来源
}

func usagePathHash(path string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(path)))
	return hex.EncodeToString(sum[:])
}

func readUsageLedger(path string) (usageLedgerDisk, error) {
	var d usageLedgerDisk
	info, err := os.Lstat(path) //nolint:gosec // daemon data-directory path
	if err != nil {
		return d, err
	}
	if !info.Mode().IsRegular() || info.Size() > usageLedgerMaxBytes {
		return d, errors.New("invalid usage ledger file")
	}
	f, err := os.Open(path) //nolint:gosec // checked regular file; same identity verified below
	if err != nil {
		return d, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return d, errors.New("usage ledger changed identity")
	}
	raw, err := io.ReadAll(io.LimitReader(f, usageLedgerMaxBytes+1))
	if err != nil || len(raw) > usageLedgerMaxBytes {
		return d, errors.New("usage ledger exceeds bound")
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return d, err
	}
	if d.Version != 1 || len(d.Records) > usageLedgerMaxSessions {
		return d, errors.New("invalid usage ledger version or count")
	}
	if d.Records == nil {
		d.Records = map[string]*usageLedgerRecord{}
	}
	for key, r := range d.Records {
		if r == nil || key == "" || r.Report.NativeSessionID != key || r.Report.LedgerEpoch == "" || r.Report.Revision == 0 {
			return d, errors.New("invalid usage ledger record")
		}
		var a usageagg.Aggregate
		if json.Unmarshal(r.Aggregate, &a) != nil {
			return d, errors.New("invalid usage aggregate")
		}
	}
	return d, nil
}

func newUsageLedger(path, machineID string, now time.Time) *daemonUsageState {
	u := &daemonUsageState{path: path, disk: usageLedgerDisk{Version: 1, MachineID: machineID, Records: map[string]*usageLedgerRecord{}}, sent: map[string]usageSentState{}, contexts: map[string]wire.SessionContext{}}
	u.persist = u.persistAtomic
	d, err := readUsageLedger(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		u.loadErr = err // preserve damaged evidence; never overwrite it
	case d.MachineID != machineID:
		u.loadErr = errors.New("usage ledger belongs to another machine")
	default:
		u.disk = d
		// 旧版本腾位时把整本账永久标成 partial；这一标记已不再使用，载入时清掉，各条记录按自己的游标定覆盖。
		if u.disk.Partial {
			u.disk.Partial = false
			u.dirty = true
		}
		u.expireLocked(now)
		for _, r := range u.disk.Records {
			if r.ReservedUntil > r.Report.Revision {
				r.Report.Revision = r.ReservedUntil
			}
			if r.Report.Revision > ^uint64(0)-usageRevisionBlock {
				u.loadErr = errors.New("usage revision exhausted")
				break
			}
			r.ReservedUntil = r.Report.Revision + usageRevisionBlock
			u.dirty = true
		}
	}
	return u
}

func (u *daemonUsageState) persistAtomic(raw []byte) error {
	dir := filepath.Dir(u.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".usage-ledger-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer func() { _ = os.Remove(name) }()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := replaceEventOutboxFile(name, u.path); err != nil {
		return err
	}
	if err := syncEventOutboxDirectory(dir); err != nil {
		actual, readErr := os.ReadFile(u.path) //nolint:gosec // fixed ledger path
		if readErr != nil || !bytes.Equal(actual, raw) {
			u.loadErr = fmt.Errorf("usage ledger commit uncertain: %w", err)
			return u.loadErr
		}
	}
	return nil
}

func usageRecordExpired(r *usageLedgerRecord, now time.Time) bool {
	touched := r.TouchedAt
	if touched.IsZero() {
		touched = r.Report.LastAt
	}
	return !touched.IsZero() && now.Sub(touched) >= usageLedgerRetention
}

func (u *daemonUsageState) expireLocked(now time.Time) {
	for id, r := range u.disk.Records {
		if usageRecordExpired(r, now) {
			delete(u.disk.Records, id)
			delete(u.sent, id)
			u.dirty = true
		}
	}
}

// The shared aggregator already uses an eviction watermark. If the whole ledger
// hits its disk budget, reduce its correction window, retaining totals and that
// same watermark. Historical replay still cannot add an evicted message twice.
func shrinkUsageWindow(r *usageLedgerRecord) bool {
	var a struct {
		Messages map[string]struct {
			At time.Time `json:"at"`
		} `json:"messages"`
	}
	if json.Unmarshal(r.Aggregate, &a) != nil || len(a.Messages) == 0 {
		return false
	}
	keys := make([]string, 0, len(a.Messages))
	for k := range a.Messages {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		x, y := a.Messages[keys[i]], a.Messages[keys[j]]
		if !x.At.Equal(y.At) {
			return x.At.Before(y.At)
		}
		return keys[i] < keys[j]
	})
	var fields map[string]json.RawMessage
	if json.Unmarshal(r.Aggregate, &fields) != nil {
		return false
	}
	var messages map[string]json.RawMessage
	if json.Unmarshal(fields["messages"], &messages) != nil {
		return false
	}
	n := max(1, len(keys)/2)
	for _, k := range keys[:n] {
		delete(messages, k)
	}
	last := keys[n-1]
	fields["messages"], _ = json.Marshal(messages)
	fields["evictedThrough"], _ = json.Marshal(struct {
		At  time.Time `json:"at"`
		Key string    `json:"key"`
	}{a.Messages[last].At, last})
	r.Aggregate, _ = json.Marshal(fields)
	if !r.Report.Final {
		r.Report.Coverage = "partial"
		r.Report.Revision++
	}
	return true
}

func (u *daemonUsageState) flush(now time.Time, force bool) error {
	u.commitMu.Lock()
	defer u.commitMu.Unlock()
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.flushLocked(now, force)
}

// flushLocked snapshots under mu and releases it for I/O. Callers hold commitMu.
func (u *daemonUsageState) flushLocked(now time.Time, force bool) error {
	if u.loadErr != nil {
		return u.loadErr
	}
	u.expireLocked(now)
	if !u.dirty || !force && !u.flushedAt.IsZero() && now.Sub(u.flushedAt) < time.Minute {
		return nil
	}
	for {
		raw, err := json.Marshal(u.disk)
		if err != nil {
			return err
		}
		if len(raw) <= usageLedgerMaxBytes {
			u.dirty = false
			u.mu.Unlock()
			err := u.persist(raw)
			u.mu.Lock()
			if err != nil {
				u.dirty = true
				return err
			}
			u.flushedAt = now
			return nil
		}
		if !shrinkLargestUsageWindow(u.disk.Records) && !u.evictOldestUsageRecordLocked() {
			return errors.New("usage ledger metadata exceeds bound")
		}
	}
}

// shrinkLargestUsageWindow 从最大的记录起，缩第一个还有纠错窗口可缩的。
// 此前只看最大的那一条：它的窗口一旦已经缩空，即使别的记录还能缩，整本账也落不了盘。
func shrinkLargestUsageWindow(records map[string]*usageLedgerRecord) bool {
	rows := make([]*usageLedgerRecord, 0, len(records))
	for _, r := range records {
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool {
		if len(rows[i].Aggregate) != len(rows[j].Aggregate) {
			return len(rows[i].Aggregate) > len(rows[j].Aggregate)
		}
		return rows[i].Report.NativeSessionID < rows[j].Report.NativeSessionID
	})
	for _, r := range rows {
		if shrinkUsageWindow(r) {
			return true
		}
	}
	return false
}

// evictOldestUsageRecordLocked 腾出最久没动的那一条，把此刻未定稿的记录标成 partial。
// 只标这一次：别的记录本身没丢东西，它们下一次带完整游标入账时恢复 complete。被腾出的那条会话之后
// 再来用量时从头另起一条（新纪元），relay 不把两个纪元相加。此前还把整本账永久置 partial，之后所有记录
// 再也回不到 complete（2026-12-18 本机账本：45 条全是 partial）。
//
// 两道上限并不相容：一条记录缩空窗口后仍有约 1.4 KB，usageLedgerMaxSessions 条撑满就超过 usageLedgerMaxBytes。
// 此前窗口都缩空后直接报错，每 30 秒重试一次、次次失败，用量检查点再也落不了盘（2026-11-04 生产：48 条、64 KB）。
func (u *daemonUsageState) evictOldestUsageRecordLocked() bool {
	oldest := ""
	for id, row := range u.disk.Records {
		if oldest == "" || row.Report.LastAt.Before(u.disk.Records[oldest].Report.LastAt) {
			oldest = id
		}
	}
	if oldest == "" {
		return false
	}
	delete(u.disk.Records, oldest)
	delete(u.sent, oldest)
	for _, row := range u.disk.Records {
		if !row.Report.Final {
			row.Report.Coverage = "partial"
			row.Report.Revision++
		}
	}
	return true
}

func (u *daemonUsageState) record(in localUsageInput, now time.Time) error {
	v := in.SessionUsage
	// 模型按名分桶（每条记录至多 wire.UsageModelsMax 个）；深度不记。
	v.Effort = ""
	// 超过 80 字节的模型不截断：置空记成「未知模型」，token 照常入账。
	if len(v.Model) > 80 {
		v.Model = ""
	}
	if v.SessionID == "" {
		return errors.New("usage has no session")
	}
	u.commitMu.Lock()
	defer u.commitMu.Unlock()
	u.mu.Lock()
	defer u.mu.Unlock()
	if v.Kind == "context" {
		u.contexts[v.SessionID] = wire.SessionContext{SessionID: v.SessionID, Used: v.ContextUsed, Window: v.ContextWindow}
		return nil
	}
	if u.loadErr != nil {
		return u.loadErr
	}
	if v.NativeSessionID == "" || len(v.NativeSessionID) > 191 || len(v.SessionID) > 191 || v.At.IsZero() {
		return errors.New("invalid native usage identity")
	}
	u.expireLocked(now)
	r := u.disk.Records[v.NativeSessionID]
	if r == nil {
		epoch, err := newEventDeliveryID()
		if err != nil {
			return err
		}
		if len(u.disk.Records) >= usageLedgerMaxSessions {
			u.evictOldestUsageRecordLocked()
		}
		r = &usageLedgerRecord{ReservedUntil: usageRevisionBlock, Report: wire.SessionUsageReport{SessionID: v.SessionID, NativeSessionID: v.NativeSessionID, Source: v.Source, LedgerEpoch: epoch, Coverage: "partial", Mode: "absolute", FirstAt: v.At}}
	}
	raw, err := usageagg.Merge(r.Aggregate, usageagg.Fact{SessionID: v.SessionID, Event: v})
	if err != nil {
		return err
	}
	var a usageagg.Aggregate
	if err := json.Unmarshal(raw, &a); err != nil {
		return err
	}
	changed := !bytes.Equal(raw, r.Aggregate) || r.Report.SessionID != v.SessionID
	if !changed && in.Cursor == nil {
		return nil
	}
	if r.Report.Revision >= r.ReservedUntil-1 {
		return errors.New("usage revision reservation exhausted")
	}
	copyRecord := *r
	copyRecord.Aggregate = raw
	copyRecord.Report.SessionID = v.SessionID
	if changed {
		copyRecord.Rejected = false
		copyRecord.Report.Revision++
		copyRecord.Report.Final = false
		copyRecord.Report.Messages = int64(a.Fact.MessageCount)
		copyRecord.Report.EstimatedUSD = a.Fact.Event.EstimatedUSD
		copyRecord.Report.Models = a.ModelTotals()
		if a.Fact.Event.Usage != nil {
			x := a.Fact.Event.Usage
			copyRecord.Report.Tokens = wire.UsageTokens{Input: x.InputTokens, Output: x.OutputTokens, CacheRead: x.CacheReadTokens, CacheWrite: x.CacheCreationTokens}
		}
		if v.At.Before(copyRecord.Report.FirstAt) {
			copyRecord.Report.FirstAt = v.At
		}
		if v.At.After(copyRecord.Report.LastAt) {
			copyRecord.Report.LastAt = v.At
		}
	}
	if in.Cursor != nil {
		cursor := *in.Cursor
		copyRecord.Cursor = &cursor
		if cursor.Partial || u.disk.Partial {
			copyRecord.Report.Coverage = "partial"
		} else {
			copyRecord.Report.Coverage = "complete"
		}
	}
	if copyRecord.Report.Coverage != r.Report.Coverage && !changed {
		copyRecord.Report.Revision++
	}
	copyRecord.Report = mergeUsageLedgerReports(r.Report, copyRecord.Report)
	copyRecord.TouchedAt = now
	copyRecord.Report.At = now
	u.disk.Records[v.NativeSessionID] = &copyRecord
	u.dirty = true
	return u.flushLocked(now, false)
}

// Reconcile the durable segment and the new local revision through the frozen
// shared contract. Same-epoch snapshots select the highest revision; overlapping
// epochs are never added (the same rule relay uses after a lost local ledger).
func mergeUsageLedgerReports(previous, candidate wire.SessionUsageReport) wire.SessionUsageReport {
	segments := make([]usageagg.Segment, 0, 2)
	for _, r := range []wire.SessionUsageReport{previous, candidate} {
		if r.Revision == 0 {
			continue
		}
		segments = append(segments, usageagg.Segment{Epoch: r.LedgerEpoch, Revision: r.Revision, Final: r.Final, Coverage: r.Coverage, Tokens: r.Tokens, Messages: r.Messages, EstimatedUSD: r.EstimatedUSD, Models: r.Models, FirstAt: r.FirstAt, LastAt: r.LastAt})
	}
	if merged, ok := usageagg.MergeSegments(segments); ok {
		candidate.LedgerEpoch = merged.Epoch
		candidate.Revision = merged.Revision
		candidate.Final = merged.Final
		candidate.Coverage = merged.Coverage
		candidate.Tokens = merged.Tokens
		candidate.Messages = merged.Messages
		candidate.EstimatedUSD = merged.EstimatedUSD
		candidate.Models = usageagg.CloneModelTotals(merged.Models)
		candidate.FirstAt = merged.FirstAt
		candidate.LastAt = merged.LastAt
	}
	return candidate
}

func usageDelta(current, previous wire.SessionUsageReport) wire.SessionUsageReport {
	r := current
	r.Final = false
	r.Mode = "delta"
	r.PrevRevision = previous.Revision
	r.Tokens.Input -= previous.Tokens.Input
	r.Tokens.Output -= previous.Tokens.Output
	r.Tokens.CacheRead -= previous.Tokens.CacheRead
	r.Tokens.CacheWrite -= previous.Tokens.CacheWrite
	r.Messages -= previous.Messages
	if previous.Revision == 0 || previous.LedgerEpoch != current.LedgerEpoch || r.Tokens.Input < 0 || r.Tokens.Output < 0 || r.Tokens.CacheRead < 0 || r.Tokens.CacheWrite < 0 || r.Messages < 0 {
		r = current
		r.Final = false
		r.Mode = "absolute"
		r.PrevRevision = 0
	}
	return r
}
