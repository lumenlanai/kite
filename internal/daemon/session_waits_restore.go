package daemon

import (
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
)

type waitRestoreAssembler struct {
	mu   sync.Mutex
	sets map[string]*waitRestoreSet
}

type waitRestoreSet struct {
	req     wire.ConvSnapshotRequest
	parts   [][]wire.ConvItem
	bytes   int
	created time.Time
}

func (a *waitRestoreAssembler) add(part wire.ConvSnapshotRequest) (wire.ConvSnapshotRequest, bool) {
	if part.RestoreID == "" && part.RestorePart == 0 && part.RestoreParts == 0 {
		return part, true
	}
	if part.RestoreID == "" || len(part.RestoreID) > 80 || part.RestoreParts < 2 || part.RestoreParts > 128 || part.RestorePart < 1 || part.RestorePart > part.RestoreParts {
		return wire.ConvSnapshotRequest{}, false
	}
	raw, err := json.Marshal(part.RestoredWaits)
	if err != nil || len(raw) > 4<<20 {
		return wire.ConvSnapshotRequest{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if a.sets == nil {
		a.sets = make(map[string]*waitRestoreSet)
	}
	for id, set := range a.sets {
		if now.Sub(set.created) > time.Minute {
			delete(a.sets, id)
		}
	}
	set := a.sets[part.RestoreID]
	if set == nil {
		set = &waitRestoreSet{req: part, parts: make([][]wire.ConvItem, part.RestoreParts), created: now}
		set.req.RestoredWaits = nil
		a.sets[part.RestoreID] = set
	}
	if len(set.parts) != part.RestoreParts || set.req.SessionID != part.SessionID || set.req.RequestID != part.RequestID || set.req.AfterSeq != part.AfterSeq || set.req.BeforeSeq != part.BeforeSeq || set.req.Limit != part.Limit || set.req.TurnOnly != part.TurnOnly {
		delete(a.sets, part.RestoreID)
		return wire.ConvSnapshotRequest{}, false
	}
	i := part.RestorePart - 1
	if set.parts[i] == nil {
		set.bytes += len(raw)
		if set.bytes > 32<<20 {
			delete(a.sets, part.RestoreID)
			return wire.ConvSnapshotRequest{}, false
		}
		set.parts[i] = append([]wire.ConvItem{}, part.RestoredWaits...)
	}
	var items []wire.ConvItem
	for _, group := range set.parts {
		if group == nil {
			return wire.ConvSnapshotRequest{}, false
		}
		items = append(items, group...)
	}
	result := set.req
	result.RestoredWaits = items
	result.RestoreID, result.RestorePart, result.RestoreParts = "", 0, 0
	delete(a.sets, part.RestoreID)
	return result, true
}

// Restore questions from the relay's common store into the current projection.
// Allocating fresh projection sequence numbers preserves normal pagination.
func (s *acpSession) restoreCommonWaits(items []wire.ConvItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range items {
		if item.Kind != "waiting" || item.WaitKind != wire.ConvWaitQuestion || item.State != "open" || !strings.HasPrefix(item.MenuID, "ask-") || s.waits[item.MenuID] != nil || s.waitTaken(item.MenuID) {
			continue
		}
		title := item.Prompt
		if len(item.Questions) > 0 && item.Questions[0].Text != "" {
			title = item.Questions[0].Text
		}
		rec := dshAskRecord{WaitID: item.MenuID, ToolCallID: strings.TrimPrefix(item.MenuID, "ask-"), Title: title, Multi: item.Multi, OpenedAt: s.clock.Now()}
		for i, option := range item.Options {
			rec.Options = append(rec.Options, dshAskOption{ID: strconv.Itoa(i + 1), Label: option.Label})
		}
		s.asks = append(s.asks, rec)
		s.attachAskLocked(rec)
	}
}
