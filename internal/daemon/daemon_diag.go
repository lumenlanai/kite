package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"golang.org/x/mod/semver"

	"github.com/lumenlanai/kite/internal/selfupdate"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

const (
	diagFileMax    = 1 << 20
	diagReuse      = 30 * time.Second
	diagFilePrefix = "daemon-diag-"
)

type linkDiagState struct {
	epoch                       uint64
	since                       time.Time
	send                        <-chan wire.Frame
	lastHeartbeatAt, lastPongAt atomic.Int64
	inbound                     atomic.Pointer[inboundQueue]
	blockers                    atomic.Pointer[blockerSnap]
}

type diagLinkSummary struct {
	State              string       `json:"state"`
	ConnectedForSec    int64        `json:"connectedForSec"`
	LastHeartbeatAgoMS int64        `json:"lastHeartbeatAgoMs"`
	LastPongAgoMS      int64        `json:"lastPongAgoMs"`
	SendQueueLen       int          `json:"sendQueueLen"`
	InboundQueueLen    int64        `json:"inboundQueueLen"`
	InboundHandler     *diagHandler `json:"inboundHandler,omitempty"`
}

type diagHandler struct {
	Type      string `json:"type"`
	ElapsedMS int64  `json:"elapsedMs"`
}

type diagGuardSummary struct {
	Shape        map[string]int `json:"shape"`
	WriterOp     string         `json:"writerOp,omitempty"`
	WriterWaitMS int64          `json:"writerWaitMs"`
	Scans        []diagScan     `json:"scans"`
}

type diagScan struct {
	AgeMS      int64 `json:"ageMs"`
	Bytes      int   `json:"bytes"`
	ScopeAll   bool  `json:"scopeAll"`
	Passes     int   `json:"passes"`
	FPSessions int   `json:"fpSessions"`
	FPLens     int   `json:"fpLens"`
}

type diagSignalSample struct {
	Available bool  `json:"available"`
	AgeMS     int64 `json:"ageMs,omitempty"`
}

type diagLogSummary struct {
	InflightMS int64 `json:"inflightMs"`
}
type diagSessionState struct {
	Live               int `json:"live"`
	Starting           int `json:"starting"`
	projectionItemsMax int
}
type diagMemory struct {
	HeapLiveMB uint64 `json:"heapLiveMB"`
	Goroutines int    `json:"goroutines"`
}
type diagWaiter struct {
	At    string `json:"at"`
	Count int    `json:"count"`
}

type diagSummary struct {
	Link    diagLinkSummary   `json:"link"`
	Guard   diagGuardSummary  `json:"guard"`
	Outbox  diagOutboxSummary `json:"outbox"`
	Log     diagLogSummary    `json:"log"`
	Memory  diagMemory        `json:"memory"`
	Waiters []diagWaiter      `json:"waiters"`
}

type daemonDiagFile struct {
	diagSummary
	Version   string             `json:"version"`
	PID       int                `json:"pid"`
	UptimeSec int64              `json:"uptimeSec"`
	Sessions  diagSessionState   `json:"sessions"`
	Conv      diagConvSummary    `json:"conv"`
	Growth    diagGrowthSummary  `json:"growth"`
	Upgrade   diagUpgradeSummary `json:"upgrade"`
	Stacks    string             `json:"stacks"`
}

func ageMillis(now time.Time, unixNano int64) int64 {
	if unixNano == 0 {
		return 0
	}
	return sinceMillis(now, time.Unix(0, unixNano))
}

func sinceMillis(now, since time.Time) int64 {
	if since.IsZero() {
		return 0
	}
	return max(0, now.Sub(since).Milliseconds())
}

func collectDiagSummary(l *RelayLink, now time.Time, signals stallSignalSet) diagSummary {
	out := diagSummary{Link: diagLinkSummary{State: "disconnected"}, Waiters: []diagWaiter{}}
	if state := l.diagLink.Load(); state != nil {
		out.Link = diagLinkSummary{
			State: "connected", ConnectedForSec: sinceMillis(now, state.since) / 1000,
			LastHeartbeatAgoMS: ageMillis(now, state.lastHeartbeatAt.Load()),
			LastPongAgoMS:      ageMillis(now, state.lastPongAt.Load()), SendQueueLen: len(state.send),
		}
		if q := state.inbound.Load(); q != nil {
			out.Link.InboundQueueLen = q.length.Load()
			if current := q.current.Load(); current != nil {
				out.Link.InboundHandler = &diagHandler{Type: current.kind, ElapsedMS: sinceMillis(now, current.start)}
			}
		}
	}
	if signal := sampleDiagSignal(signals, "heartbeat"); signal.Available {
		out.Link.LastHeartbeatAgoMS = signal.AgeMS
	}
	guard := secretEgressGuard()
	shape := guard.Shape()
	op, since := guard.WriterWait()
	out.Guard = diagGuardSummary{WriterOp: op, WriterWaitMS: sinceMillis(now, since), Scans: []diagScan{},
		Shape: map[string]int{
			"entries": shape.Entries, "held": shape.Held, "fpSessions": shape.FPSessions, "fpLens": shape.FPLens,
			"legacyGroups": shape.LegacyGroups, "machineLens": shape.MachineLens, "taintScopes": shape.TaintScopes,
			"taintsMaxPerScope": shape.TaintsMaxPerScope, "coversMax": shape.CoversMax,
		}}
	scans := guard.Inflight()
	sort.Slice(scans, func(i, j int) bool { return scans[i].Took > scans[j].Took })
	for _, scan := range scans[:min(8, len(scans))] {
		out.Guard.Scans = append(out.Guard.Scans, diagScan{AgeMS: scan.Took.Milliseconds(), Bytes: scan.Bytes, ScopeAll: scan.ScopeAll,
			Passes: scan.Passes, FPSessions: scan.FPSessions, FPLens: scan.FPLens})
	}
	out.Outbox = l.collectOutboxDiag(now)
	out.Log.InflightMS = sampleDiagSignal(signals, "log").AgeMS
	sample := [1]metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	metrics.Read(sample[:])
	out.Memory = diagMemory{HeapLiveMB: sample[0].Value.Uint64() >> 20, Goroutines: runtime.NumGoroutine()}
	return out
}

func sampleDiagSignal(signals stallSignalSet, name string) diagSignalSample {
	if signal := signals[name]; signal != nil {
		if age, ok := signal.Sample(); ok {
			return diagSignalSample{Available: true, AgeMS: max(0, age)}
		}
	}
	return diagSignalSample{}
}

type diagService struct {
	link          *RelayLink
	dir           string
	now           func() time.Time
	current       atomic.Pointer[diagJob]
	writeOverride atomic.Pointer[func(string, daemonDiagFile) error]
}

type diagJob struct {
	path   string
	result atomic.Pointer[diagResult]
}

type diagResult struct {
	finished time.Time
	sum      diagSummary
	err      error
}

var activeDaemonDiag atomic.Pointer[diagService]

func startDiagTrigger(ctx context.Context, l *RelayLink) {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	d := &diagService{link: l, dir: filepath.Join(home, ".config", "kite", "diag"), now: time.Now}
	activeDaemonDiag.Store(d)
	go func() {
		defer activeDaemonDiag.CompareAndSwap(d, nil)
		_ = ensureDaemonDiagDir(d.dir)
		d.pollTrigger(ctx)
	}()
}

func (d *diagService) pollTrigger(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	request := filepath.Join(d.dir, "request")
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if fi, err := os.Lstat(request); err == nil && fi.Mode().IsRegular() && os.Remove(request) == nil {
				_, _, _, _ = d.request()
			}
		}
	}
}

func requestDiag(_ string) (path string, sum diagSummary, accepted bool, err error) {
	if d := activeDaemonDiag.Load(); d != nil {
		return d.request()
	}
	return "", diagSummary{}, false, errors.New(agenttext.T(agenttext.ZH, "daemon.diag.not_ready", nil))
}

func (d *diagService) request() (path string, sum diagSummary, accepted bool, err error) {
	for {
		now := d.now()
		old := d.current.Load()
		if old != nil {
			result := old.result.Load()
			if result == nil {
				return old.path, diagSummary{}, true, nil
			}
			if now.Sub(result.finished) < diagReuse {
				return old.path, result.sum, false, result.err
			}
		}
		path := filepath.Join(d.dir, diagFilePrefix+now.Format("20060102-150405")+".json")
		job := &diagJob{path: path}
		if d.current.CompareAndSwap(old, job) {
			go d.generate(job, now)
			return path, diagSummary{}, true, nil
		}
	}
}

func (d *diagService) generate(job *diagJob, now time.Time) {
	signals := daemonStallSignals(d.link, now)
	summary := collectDiagSummary(d.link, now, signals)
	stacks, waiters := daemonStacks(512 << 10)
	summary.Waiters = waiters
	file := daemonDiagFile{
		diagSummary: summary, Stacks: stacks, Version: buildOptions.Version,
		PID: os.Getpid(), UptimeSec: sinceMillis(now, daemonStartedAt) / 1000,
		Conv: d.link.collectConvDiag(now), Growth: d.link.collectGrowthDiag(summary.Guard), Upgrade: d.link.collectUpgradeDiag(),
	}
	file.Conv.Available = signals["conv"] != nil
	if sup := d.link.sup; sup != nil {
		if counts := sup.diagSessions.Load(); counts != nil {
			file.Sessions = *counts
			file.Conv.ProjectionItemsMax = max(file.Conv.ProjectionItemsMax, counts.projectionItemsMax)
		}
	}
	write := writeDaemonDiag
	if override := d.writeOverride.Load(); override != nil {
		write = *override
	}
	err := write(job.path, file)
	summary.Waiters = summary.Waiters[:min(5, len(summary.Waiters))]
	job.result.Store(&diagResult{finished: d.now(), sum: summary, err: err})
}

func ensureDaemonDiagDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return errors.New(agenttext.T(agenttext.ZH, "daemon.diag.invalid_directory", nil))
	}
	if fi.Mode().Perm() != 0700 {
		if err := os.Chmod(dir, 0700); err != nil {
			return err
		}
	}
	return nil
}

func writeDaemonDiag(path string, report daemonDiagFile) error {
	dir := filepath.Dir(path)
	if err := ensureDaemonDiagDir(dir); err != nil {
		return err
	}
	raw, err := json.Marshal(report)
	for err == nil && len(raw) > diagFileMax && len(report.Stacks) > 0 {
		end := len(report.Stacks) / 2
		for !utf8.RuneStart(report.Stacks[end]) {
			end--
		}
		report.Stacks = report.Stacks[:end]
		raw, err = json.Marshal(report)
	}
	if err != nil {
		return err
	}
	if len(raw) > diagFileMax {
		return errors.New(agenttext.T(agenttext.ZH, "daemon.diag.too_large", nil))
	}

	f, err := os.CreateTemp(dir, ".daemon-diag-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0600); err != nil {
		_ = f.Close()
		return err
	}
	_, writeErr := f.Write(raw)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	return pruneDaemonDiags(dir)
}

func pruneDaemonDiags(dir string) error {
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var names []string
	for _, file := range files {
		name := file.Name()
		stamp, ok := strings.CutPrefix(name, diagFilePrefix)
		if ok && filepath.Ext(stamp) == ".json" && file.Type().IsRegular() {
			if _, err := time.Parse("20060102-150405", strings.TrimSuffix(stamp, ".json")); err == nil {
				names = append(names, name)
			}
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	for _, name := range names[min(5, len(names)):] {
		err := os.Remove(filepath.Join(dir, name))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func diagInboundKind(m inboundMsg) string {
	if m.binary != nil {
		return "binary"
	}
	switch m.frame.Type {
	case wire.TypeTermDeliver, wire.TypeSessionStart, wire.TypeDaemonRestart, wire.TypeDaemonUpgrade,
		wire.TypeRemoteExecRequest, wire.TypeRemoteAgentRequest, wire.TypeAdminInput:
		return string(m.frame.Type)
	default:
		return "other"
	}
}

type diagStackGroup struct {
	frames   string
	count    int
	priority bool
}

func daemonStacks(limit int) (string, []diagWaiter) {
	var raw []byte
	for size := 2 << 20; size <= 8<<20; size *= 2 {
		raw = make([]byte, size)
		n := runtime.Stack(raw, true)
		if n < size {
			raw = raw[:n]
			break
		}
	}
	defer clear(raw)
	return summarizeDaemonStacks(string(raw), limit)
}

func summarizeDaemonStacks(raw string, limit int) (string, []diagWaiter) {
	groups := make(map[string]int)
	waiting := make(map[string]int)
	for _, stack := range strings.Split(raw, "\n\n") {
		lines := strings.Split(stack, "\n")
		if len(lines) < 3 || !strings.HasPrefix(lines[0], "goroutine ") {
			continue
		}
		var frames []string
		var first string
		for i := 1; i+1 < len(lines) && len(frames) < 32; i += 2 {
			fn := lines[i]
			at := strings.LastIndexByte(fn, '(')
			if at < 0 || !strings.HasPrefix(lines[i+1], "\t") || strings.HasPrefix(fn, "created by ") {
				break
			}
			fn = fn[:at]
			location := strings.TrimSpace(lines[i+1])
			frames = append(frames, fn+"(…)\n\t"+location+"\n")
			if strings.HasPrefix(fn, "runtime.") || strings.HasPrefix(fn, "internal/sync.") ||
				strings.HasPrefix(fn, "sync.runtime_") || fn == "sync.(*Mutex).lockSlow" {
				continue
			}
			if first == "" {
				first = fn
			} else if isDiagLock(first) && !isDiagLock(fn) {
				waiting[location+" "+fn]++
				first = "-"
			}
		}
		if len(frames) > 0 {
			groups[strings.Join(frames, "")]++
		}
	}

	stackGroups := make([]diagStackGroup, 0, len(groups))
	for frames, count := range groups {
		priority := strings.Contains(frames, "secretguard") || strings.Contains(frames, "sync.(*RWMutex)") ||
			strings.Contains(frames, "sync.(*Mutex)") || strings.Contains(frames, "ProcSupervisor") || strings.Contains(frames, "RelayLink")
		stackGroups = append(stackGroups, diagStackGroup{frames: frames, count: count, priority: priority})
	}
	sort.Slice(stackGroups, func(i, j int) bool {
		a, b := stackGroups[i], stackGroups[j]
		if a.priority != b.priority {
			return a.priority
		}
		if a.count != b.count {
			return a.count > b.count
		}
		return a.frames < b.frames
	})
	var out strings.Builder
	for _, group := range stackGroups[:min(25, len(stackGroups))] {
		header := fmt.Sprintf("goroutine group (%d)\n", group.count)
		if out.Len()+len(header)+len(group.frames)+1 > limit {
			continue
		}
		out.WriteString(header)
		out.WriteString(group.frames)
		out.WriteByte('\n')
	}

	waiters := make([]diagWaiter, 0, len(waiting))
	for at, count := range waiting {
		waiters = append(waiters, diagWaiter{At: at, Count: count})
	}
	sort.Slice(waiters, func(i, j int) bool {
		if waiters[i].Count != waiters[j].Count {
			return waiters[i].Count > waiters[j].Count
		}
		return waiters[i].At < waiters[j].At
	})
	return out.String(), waiters[:min(20, len(waiters))]
}

func isDiagLock(fn string) bool {
	switch fn {
	case "sync.(*Mutex).Lock", "sync.(*RWMutex).Lock", "sync.(*RWMutex).RLock":
		return true
	default:
		return false
	}
}

func stackPart(n, total int) string { return fmt.Sprintf("%d/%d", n, total) }

func boundedJSONStacks(stacks string, budget int) []string {
	var parts []string
	for stacks != "" {
		n := min(560, len(stacks))
		for n < len(stacks) && !utf8.RuneStart(stacks[n]) {
			n--
		}
		part := stacks[:n]
		encoded, _ := json.Marshal(part)
		budget -= len(encoded) + 180 // envelope, part number and newline
		if budget < 0 {
			break
		}
		parts = append(parts, part)
		stacks = stacks[n:]
	}
	return parts
}

type diagOutboxSummary struct {
	Available        bool  `json:"available"`
	Entries          int   `json:"entries"`
	Watermarks       int   `json:"watermarks"`
	CommitInflightMS int64 `json:"commitInflightMs"`
	LastCommitMS     int64 `json:"lastCommitMs"`
}

type diagFileUsage struct {
	Files int   `json:"files"`
	Bytes int64 `json:"bytes"`
}

type diagGrowthSummary struct {
	Available         bool          `json:"available"`
	EventOutbox       diagFileUsage `json:"eventOutbox"`
	SessionDeliveries diagFileUsage `json:"sessionDeliveries"`
	DSHRecords        diagFileUsage `json:"dshRecords"`
	ACPRecords        diagFileUsage `json:"acpRecords"`
	OutboxWatermarks  int           `json:"outboxWatermarks"`
	OutboxEpoch       bool          `json:"outboxEpoch"`
	TaintScopes       int           `json:"taintScopes"`
	CoversMax         int           `json:"coversMax"`
}

type diagUpgradeSummary struct {
	InProgress      bool      `json:"inProgress"`
	Target          string    `json:"target,omitempty"`
	RunID           string    `json:"runId,omitempty"`
	FailedVersions  []string  `json:"failedVersions"`
	DownloadState   string    `json:"downloadState"`
	DownloadRetryAt time.Time `json:"downloadRetryAt,omitzero"`
}

func (l *RelayLink) collectOutboxDiag(now time.Time) diagOutboxSummary {
	box := l.eventOutboxDiag.Load()
	if box == nil {
		return diagOutboxSummary{}
	}
	shape := box.diagShape.Load()
	if shape == nil {
		return diagOutboxSummary{}
	}
	return diagOutboxSummary{
		Available: true, Entries: shape.entries, Watermarks: shape.watermarks,
		CommitInflightMS: ageMillis(now, box.commitSince.Load()), LastCommitMS: box.lastCommitMs.Load(),
	}
}

func (l *RelayLink) collectGrowthDiag(guard diagGuardSummary) diagGrowthSummary {
	out := diagGrowthSummary{TaintScopes: guard.Shape["taintScopes"], CoversMax: guard.Shape["coversMax"]}
	if box := l.eventOutboxDiag.Load(); box != nil {
		if shape := box.diagShape.Load(); shape != nil {
			out.OutboxWatermarks, out.OutboxEpoch = shape.watermarks, shape.epoch
		}
	}
	if l.eventOutboxPath != "" {
		out.Available = true
		out.EventOutbox = statDiagFileUsage(l.eventOutboxPath)
	}
	if l.sup != nil && l.sup.state != nil && l.sup.state.path != "" {
		out.Available = true
		dir := filepath.Dir(l.sup.state.path)
		out.SessionDeliveries = statDiagFileUsage(filepath.Join(dir, "session-deliveries"))
		out.DSHRecords = statDiagFileUsage(filepath.Join(dir, "dsh-records"))
		out.ACPRecords = statDiagFileUsage(filepath.Join(dir, "acp-records"))
	}
	return out
}

func statDiagFileUsage(path string) diagFileUsage {
	var usage diagFileUsage
	_ = filepath.WalkDir(path, func(_ string, entry fs.DirEntry, walkErr error) error {
		if walkErr == nil && entry.Type().IsRegular() {
			if info, err := entry.Info(); err == nil {
				usage.Files++
				usage.Bytes += info.Size()
			}
		}
		return nil
	})
	return usage
}

func (l *RelayLink) collectUpgradeDiag() diagUpgradeSummary {
	out := diagUpgradeSummary{FailedVersions: []string{}, DownloadState: "ok"}
	if l.upgradeDownloadRebuilt.Load() {
		out.DownloadState = "rebuilt"
	}
	if snapshot := l.upgradeProgressSnap.Load(); snapshot != nil {
		out.InProgress, out.Target, out.RunID = snapshot.InProgress, snapshot.Target, snapshot.RunID
		if !snapshot.DownloadRetryAt.IsZero() {
			out.DownloadState, out.DownloadRetryAt = "waiting", snapshot.DownloadRetryAt
		}
	}
	executable := os.Executable
	if l.upgradeExe != nil {
		executable = l.upgradeExe
	}
	if path, err := executable(); err == nil {
		for _, version := range selfupdate.ReadFailedVersions(filepath.Dir(path)) {
			if len(version) <= 96 && semver.IsValid(version) {
				out.FailedVersions = append(out.FailedVersions, version)
			}
		}
	}
	return out
}
