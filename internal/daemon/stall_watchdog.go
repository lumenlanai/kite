package daemon

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

// stallSignal supplies an age in milliseconds. A zero age means the source
// is idle; ok=false means it has no sample.
type stallSignal interface {
	Name() string
	Sample() (v int64, ok bool)
}

type stallSignalSet map[string]stallSignal

var registeredStallSignals atomic.Pointer[stallSignalSet]

func registerStallSignal(s stallSignal) {
	for {
		old := registeredStallSignals.Load()
		next := make(stallSignalSet)
		if old != nil {
			for name, signal := range *old {
				next[name] = signal
			}
		}
		next[s.Name()] = s
		if registeredStallSignals.CompareAndSwap(old, &next) {
			return
		}
	}
}

type stallSignalFunc struct {
	name   string
	sample func() (int64, bool)
}

func (s stallSignalFunc) Name() string          { return s.name }
func (s stallSignalFunc) Sample() (int64, bool) { return s.sample() }

func init() {
	registerStallSignal(stallSignalFunc{name: "log", sample: func() (int64, bool) {
		return ageMillis(time.Now(), logInflightSince.Load()), true
	}})
	registerStallSignal(stallSignalFunc{name: "guard_writer", sample: func() (int64, bool) {
		guard := secretEgressGuard()
		_, since := guard.WriterWait()
		return sinceMillis(time.Now(), since), guard != nil
	}})
	registerStallSignal(stallSignalFunc{name: "guard_scan", sample: func() (int64, bool) {
		guard := secretEgressGuard()
		var oldest int64
		for _, s := range guard.Inflight() {
			oldest = max(oldest, s.Took.Milliseconds())
		}
		return oldest, guard != nil
	}})
}

func daemonStallSignals(l *RelayLink, now time.Time) stallSignalSet {
	signals := make(stallSignalSet)
	if registered := registeredStallSignals.Load(); registered != nil {
		for name, signal := range *registered {
			signals[name] = signal
		}
	}
	signals["heartbeat"] = stallSignalFunc{name: "heartbeat", sample: func() (int64, bool) {
		state := l.diagLink.Load()
		if state == nil {
			return 0, false
		}
		when := state.lastHeartbeatAt.Load()
		if when == 0 {
			when = state.since.UnixNano()
		}
		return ageMillis(now, when), true
	}}
	signals["inbound"] = stallSignalFunc{name: "inbound", sample: func() (int64, bool) {
		state := l.diagLink.Load()
		if state == nil {
			return 0, false
		}
		queue := state.inbound.Load()
		if queue == nil {
			return 0, false
		}
		if current := queue.current.Load(); current != nil {
			return sinceMillis(now, current.start), true
		}
		return 0, true
	}}
	return signals
}

type stallWatchdog struct {
	link                         *RelayLink
	now                          func() time.Time
	out                          io.Writer
	began, lastSummary, lastDump time.Time
	dumpDay                      string
	dumps                        int
	samples                      atomic.Int64
	episodes                     atomic.Int64
}

func startStallWatchdog(ctx context.Context, l *RelayLink, _ *zap.Logger) {
	if os.Getenv("KITE_DAEMON_STALL_WATCHDOG") == "0" {
		return
	}
	w := &stallWatchdog{link: l, now: time.Now, out: os.Stderr}
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				w.tick()
			}
		}
	}()
}

func (w *stallWatchdog) tick() {
	now := w.now()
	w.samples.Add(1)
	signals := daemonStallSignals(w.link, now)
	var trigger string
	for _, candidate := range []struct {
		name  string
		limit time.Duration
	}{
		{"heartbeat", w.link.cfg.Heartbeat + 10*time.Second},
		{"log", 5 * time.Second}, {"guard_writer", 5 * time.Second}, {"guard_scan", 10 * time.Second},
		{"outbox", 5 * time.Second}, {"inbound", 10 * time.Second}, {"conv", time.Minute},
	} {
		if signal := signals[candidate.name]; signal != nil {
			if age, ok := signal.Sample(); ok && age > candidate.limit.Milliseconds() {
				trigger = candidate.name
				break
			}
		}
	}
	if trigger == "" {
		if !w.began.IsZero() {
			w.write(stallLine{Event: "stall_ended", EpisodeMS: sinceMillis(now, w.began)})
			w.began = time.Time{}
		}
		return
	}
	started := w.began.IsZero()
	if started {
		w.began = now
		w.episodes.Add(1)
	}
	if !started && now.Sub(w.lastSummary) < 30*time.Second {
		return
	}
	w.lastSummary = now
	summary := collectDiagSummary(w.link, now, signals)
	line := stallLine{
		Event: "stall", Trigger: trigger, EpisodeMS: sinceMillis(now, w.began),
		HeartbeatIdleMS: summary.Link.LastHeartbeatAgoMS, LogInflightMS: summary.Log.InflightMS,
		GuardWriterOp: summary.Guard.WriterOp, GuardWriterWaitMS: summary.Guard.WriterWaitMS,
		GuardScans: summary.Guard.Scans, GuardShape: summary.Guard.Shape,
		Goroutines: summary.Memory.Goroutines, HeapLiveMB: summary.Memory.HeapLiveMB,
	}
	w.write(line)
	day := now.Format("2006-01-02")
	if day != w.dumpDay {
		w.dumpDay, w.dumps = day, 0
	}
	if !started || w.dumps >= 6 || !w.lastDump.IsZero() && now.Sub(w.lastDump) < 10*time.Minute {
		return
	}
	w.lastDump = now
	w.dumps++
	stacks, _ := daemonStacks(40 << 10)
	parts := boundedJSONStacks(stacks, (64<<10)-4000)
	for part, chunk := range parts {
		w.write(stallLine{Event: "stall_stacks", Trigger: trigger, Part: stackPart(part+1, len(parts)), Stacks: chunk})
	}
}

type stallLine struct {
	Event             string         `json:"event"`
	Trigger           string         `json:"trigger,omitempty"`
	EpisodeMS         int64          `json:"episodeMs,omitempty"`
	HeartbeatIdleMS   int64          `json:"heartbeatIdleMs,omitempty"`
	LogInflightMS     int64          `json:"logInflightMs,omitempty"`
	GuardWriterOp     string         `json:"guardWriterOp,omitempty"`
	GuardWriterWaitMS int64          `json:"guardWriterWaitMs,omitempty"`
	GuardScans        []diagScan     `json:"guardScans,omitempty"`
	GuardShape        map[string]int `json:"guardShape,omitempty"`
	Goroutines        int            `json:"goroutines,omitempty"`
	HeapLiveMB        uint64         `json:"heapLiveMB,omitempty"`
	Part              string         `json:"part,omitempty"`
	Stacks            string         `json:"stacks,omitempty"`
}

func (w *stallWatchdog) write(line stallLine) {
	data, err := json.Marshal(line)
	if err == nil && len(data) < 4000 {
		_, _ = w.out.Write(append(data, '\n'))
	}
}
