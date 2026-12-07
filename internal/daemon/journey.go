package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/journey"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// daemonJourney 是诊断上报，三版都有：事件进按本机身份分文件的持久队列，relay 在 hello.ack 里声明收诊断后
// 每 5 秒投一批，relay 回 journey.ack 后结清。挂在链接上（RelayLink.journey），经链接的宿主取配置与发送通道。
type daemonJourney struct {
	host daemonext.DaemonHost

	journeyReady   atomic.Bool
	journeyQueue   *journey.Outbox
	journeyMachine string
	journeyMu      sync.Mutex
}

// A different machine identity opens a different file: old unacknowledged facts
// can never be uploaded under a newly enrolled account or device.
func (l *daemonJourney) currentJourneyQueue() *journey.Outbox {
	if l.host == nil {
		return nil
	}
	machine := l.host.MachineID()
	if !journey.ValidID(machine) {
		return nil
	}
	l.journeyMu.Lock()
	defer l.journeyMu.Unlock()
	if l.journeyMachine == machine && l.journeyQueue != nil {
		return l.journeyQueue
	}
	sum := sha256.Sum256([]byte(machine))
	path := filepath.Join(l.host.StateDir(), "journey-"+hex.EncodeToString(sum[:16])+".json")
	q, err := journey.OpenOutbox(path, 1024, 2*1024*1024)
	if err != nil {
		l.host.LogOutboxError(agenttext.T(agenttext.ZH, "journey.outbox_open_failed", nil), err, wire.TypeJourneyEvents)
		return nil
	}
	if l.journeyMachine != "" && l.journeyMachine != machine {
		l.journeyReady.Store(false)
	}
	l.journeyMachine, l.journeyQueue = machine, q
	return q
}
func (l *daemonJourney) initJourney() {
	if l.currentJourneyQueue() == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-l.host.Context().Done():
				return
			case <-ticker.C:
			}
			if !l.journeyReady.Load() {
				continue
			}
			queue := l.currentJourneyQueue()
			if queue == nil || !l.journeyReady.Load() {
				continue
			}
			if err := queue.EnsureDeliveryGap(journey.Event{ID: uuid.NewString(), Schema: journey.SchemaVersion, Source: "daemon", OccurredAt: time.Now().UTC(), OS: runtime.GOOS, Arch: runtime.GOARCH, Version: journey.Version(l.host.Facts().Version)}); err != nil {
				l.host.LogOutboxError(agenttext.T(agenttext.ZH, "journey.gap_not_persisted", nil), err, wire.TypeJourneyEvents)
			}
			batch, _ := queue.Batch(20)
			if len(batch) == 0 {
				continue
			}
			frame, err := wire.NewFrame(wire.TypeJourneyEvents, wire.JourneyEvents{Events: batch})
			if err == nil {
				l.host.Emit(frame)
			}
		}
	}()
}
func (l *daemonJourney) noteJourney(e journey.Event) {
	if l.host == nil || l.host.Context() == nil {
		return
	} // isolated legacy dispatcher harnesses
	q := l.currentJourneyQueue()
	if q == nil {
		return
	}
	if e.ID == "" {
		e.ID = uuid.NewString()
	}
	e.Schema, e.Source = journey.SchemaVersion, "daemon"
	if e.OccurredAt.IsZero() {
		e.OccurredAt = time.Now().UTC()
	}
	e.Version, e.OS, e.Arch = journey.Version(l.host.Facts().Version), runtime.GOOS, runtime.GOARCH
	// Identity is receiver-owned. Machine binding lives in the private queue filename.
	if !journey.ValidID(e.AttemptID) {
		e.AttemptID = ""
	}
	if err := q.Append(e); err != nil {
		l.host.LogOutboxError(agenttext.T(agenttext.ZH, "journey.event_not_queued", nil), err, wire.TypeJourneyEvents)
	}
}
func (l *daemonJourney) ackJourney(ids, rejected []string) {
	q := l.currentJourneyQueue()
	if q != nil {
		if err := q.Settle(ids, rejected); err != nil {
			l.host.LogOutboxError(agenttext.T(agenttext.ZH, "journey.ack_not_persisted", nil), err, wire.TypeJourneyAck)
		}
	}
}
