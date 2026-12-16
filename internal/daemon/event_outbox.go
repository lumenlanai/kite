package daemon

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/wire"
)

const (
	daemonEventOutboxFile     = "event-outbox.json"
	daemonEventOutboxVersion  = 1
	daemonEventOutboxMaxBytes = 64 << 20
	eventOutboxMaxInFlight    = 16
)

// eventOutboxEntry keeps the exact frame that must be retried. DeliveryID and SessionSeq are
// assigned before the first durable write and never regenerated, so a relay can safely collapse
// the crash window between accepting an event and the daemon durably recording its ACK.
type eventOutboxEntry struct {
	SessionID     string     `json:"sessionId,omitempty"`
	RestartStream string     `json:"restartStream,omitempty"`
	Frame         wire.Frame `json:"frame"`
	// StartCommitted is set only after the child is registered and TUI restore state is durable.
	// It survives the narrow crash window before ACK deletion so startup can distinguish a truly
	// restorable process from a reservation that never produced a child.
	StartCommitted bool `json:"startCommitted,omitempty"`
}

type eventOutboxDisk struct {
	Version        int                `json:"version"`
	Epoch          string             `json:"epoch,omitempty"`
	MachineID      string             `json:"machineId,omitempty"`
	NextSessionSeq map[string]int64   `json:"nextSessionSeq"`
	Entries        []eventOutboxEntry `json:"entries,omitempty"`
}

type eventOutboxDiagShape struct {
	entries, watermarks int
	epoch               bool
}

// eventOutbox is deliberately a tiny whole-file journal. P0 outcomes are low-frequency and small;
// rewriting one fsync'd JSON document makes enqueue and ACK deletion transactional without a WAL
// recovery protocol. The file remains after the last ACK because per-session sequence watermarks
// must survive daemon restarts too.
type eventOutbox struct {
	commitMu sync.Mutex
	mu       sync.Mutex

	commitSince  atomic.Int64
	lastCommitMs atomic.Int64
	diagShape    atomic.Pointer[eventOutboxDiagShape]
	unpublished  map[string]struct{} // durable entries awaiting their live ordering state

	path string
	disk eventOutboxDisk

	// sentEpoch is process-local. Session entries are attempted once per live WebSocket;
	// restart heads retry after one second. A new epoch replays every unacknowledged identity.
	sentEpoch     map[string]uint64
	restartSentAt map[string]time.Time
	reserve       *os.File
	rrCursor      int

	// persist is injectable so failure-path tests can prove that callers do not consume
	// generation/dedupe state before the fsync+rename transaction commits.
	persist func(eventOutboxDisk) error
	// syncDirectory is injectable only for the post-rename uncertainty tests. Production always
	// uses syncEventOutboxDirectory.
	syncDirectory func(string) error
	// fatalErr fail-stops the journal after a post-rename outcome cannot be reconciled. Continuing
	// could overwrite an already-committed identity with a retry carrying a new DeliveryID.
	fatalErr     error
	epochEnabled bool
	epochPending bool
	needsRotate  bool
}

func (l *RelayLink) registerOutboxStallSignal() {
	registerStallSignal(stallSignalFunc{name: "outbox", sample: func() (int64, bool) {
		box := l.eventOutboxDiag.Load()
		if box == nil {
			return 0, false
		}
		return ageMillis(time.Now(), box.commitSince.Load()), true
	}})
}

func daemonEventOutboxPath() string {
	confPath := strings.TrimSpace(os.Getenv("KITE_DAEMON_CONF_FILE"))
	if confPath == "" {
		confPath = defaultConfFile()
	}
	if confPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(confPath), daemonEventOutboxFile)
}

func newEventOutbox(path string, machineIDs ...string) (result *eventOutbox, resultErr error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("daemon event outbox path is empty")
	}
	expectedMachineID := ""
	if len(machineIDs) > 0 {
		expectedMachineID = strings.TrimSpace(machineIDs[0])
	}
	o := &eventOutbox{
		path: path,
		disk: eventOutboxDisk{
			Version:        daemonEventOutboxVersion,
			MachineID:      expectedMachineID,
			NextSessionSeq: make(map[string]int64),
		},
		sentEpoch:     make(map[string]uint64),
		syncDirectory: syncEventOutboxDirectory,
	}
	o.reserve, _ = os.Open(os.DevNull)
	defer func() {
		if resultErr != nil && o.reserve != nil {
			_ = o.reserve.Close()
		}
	}()
	o.persist = o.persistAtomic

	info, err := os.Lstat(path) //nolint:gosec // path is derived from daemon config, never a request
	if errors.Is(err, os.ErrNotExist) {
		o.disk.Epoch, err = newEventDeliveryID()
		if err != nil {
			return nil, err
		}
		// Materialize and fsync the empty journal now. Capability negotiation must reflect an
		// actually writable durable path, not discover a permissions/full-disk failure only when
		// the first user terminal event arrives.
		if err := o.persistAtomic(o.disk); err != nil {
			return nil, fmt.Errorf("initialize daemon event outbox: %w", err)
		}
		o.publishDiskLocked(o.disk)
		return o, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat daemon event outbox: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > daemonEventOutboxMaxBytes {
		return nil, errors.New("daemon event outbox is not a bounded regular file")
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0) //nolint:gosec // config-derived private journal
	if err != nil {
		return nil, fmt.Errorf("open daemon event outbox: %w", err)
	}
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		_ = file.Close()
		return nil, errors.New("daemon event outbox changed identity while opening")
	}
	data, err := io.ReadAll(io.LimitReader(file, daemonEventOutboxMaxBytes+1))
	if err != nil || len(data) > daemonEventOutboxMaxBytes {
		_ = file.Close()
		return nil, errors.New("read daemon event outbox failed or exceeded size bound")
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("chmod daemon event outbox: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("fsync daemon event outbox permissions: %w", err)
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	var disk eventOutboxDisk
	if err := json.Unmarshal(data, &disk); err != nil {
		// Fail closed: overwriting a damaged journal would silently discard possibly-unacked P0
		// outcomes. Startup keeps the file intact and disables reliable emission until repaired.
		return nil, fmt.Errorf("decode daemon event outbox: %w", err)
	}
	if err := validateEventOutboxDisk(disk); err != nil {
		return nil, err
	}
	if expectedMachineID != "" {
		switch {
		case disk.MachineID == "" && len(disk.Entries) > 0:
			return nil, errors.New("daemon event outbox with pending entries is not bound to a machine identity")
		case disk.MachineID == "":
			disk.MachineID = expectedMachineID
			if err := o.persistAtomic(disk); err != nil {
				return nil, fmt.Errorf("bind daemon event outbox machine identity: %w", err)
			}
		case disk.MachineID != expectedMachineID && len(disk.Entries) > 0:
			return nil, fmt.Errorf("daemon event outbox belongs to machine %q, current machine is %q", disk.MachineID, expectedMachineID)
		case disk.MachineID != expectedMachineID:
			// With no pending delivery, rebinding is safe and restores availability after an explicit
			// re-enrollment changes machine identity. Reset old per-session watermarks as identity-
			// scoped metadata; pending entries are never migrated across this boundary.
			disk.MachineID = expectedMachineID
			disk.NextSessionSeq = make(map[string]int64)
			if err := o.persistAtomic(disk); err != nil {
				return nil, fmt.Errorf("rebind empty daemon event outbox machine identity: %w", err)
			}
		}
	}
	if disk.NextSessionSeq == nil {
		disk.NextSessionSeq = make(map[string]int64)
	}
	o.publishDiskLocked(cloneEventOutboxDisk(disk))
	return o, nil
}

func (o *eventOutbox) publishDiskLocked(disk eventOutboxDisk) {
	o.disk = disk
	o.diagShape.Store(&eventOutboxDiagShape{
		entries: len(disk.Entries), watermarks: len(disk.NextSessionSeq), epoch: disk.Epoch != "",
	})
}

func validateEventOutboxDisk(disk eventOutboxDisk) error {
	if disk.Epoch != "" {
		raw, err := hex.DecodeString(disk.Epoch)
		if err != nil || len(raw) != 16 {
			return errors.New("invalid outbox epoch")
		}
	}
	if disk.Version != daemonEventOutboxVersion {
		return fmt.Errorf("unsupported daemon event outbox version %d", disk.Version)
	}
	if len(disk.MachineID) > 191 || strings.TrimSpace(disk.MachineID) != disk.MachineID {
		return errors.New("daemon event outbox contains invalid machine identity")
	}
	for sessionID, seq := range disk.NextSessionSeq {
		if strings.TrimSpace(sessionID) == "" || seq < 0 {
			return errors.New("daemon event outbox contains invalid sequence watermark")
		}
	}
	ids := make(map[string]struct{}, len(disk.Entries))
	lastSeq := make(map[string]int64)
	for _, entry := range disk.Entries {
		if entry.streamKey() == "" || entry.Frame.DeliveryID == "" || entry.Frame.SessionSeq <= 0 {
			return errors.New("daemon event outbox contains incomplete identity")
		}
		if !isCriticalDaemonEvent(entry.Frame.Type) {
			return fmt.Errorf("daemon event outbox contains non-critical type %q", entry.Frame.Type)
		}
		if entry.StartCommitted && entry.Frame.Type != wire.TypeSessionStarted {
			return errors.New("daemon event outbox commits a non-start event")
		}
		payloadSessionID, err := criticalDaemonEventSessionID(entry.Frame)
		if err != nil || payloadSessionID != entry.streamKey() || (entry.Frame.Type == wire.TypeDaemonRestartResult) != (entry.RestartStream != "") {
			return fmt.Errorf("daemon event outbox session identity mismatch for %q", entry.SessionID)
		}
		if _, err := marshalDaemonEventForLimit(entry.Frame); err != nil {
			return err
		}
		if _, duplicate := ids[entry.Frame.DeliveryID]; duplicate {
			return fmt.Errorf("daemon event outbox contains duplicate delivery id %q", entry.Frame.DeliveryID)
		}
		ids[entry.Frame.DeliveryID] = struct{}{}
		if entry.Frame.SessionSeq <= lastSeq[entry.streamKey()] {
			return fmt.Errorf("daemon event outbox session %q is not FIFO", entry.SessionID)
		}
		lastSeq[entry.streamKey()] = entry.Frame.SessionSeq
	}
	for sessionID, seq := range lastSeq {
		if disk.NextSessionSeq[sessionID] < seq {
			return fmt.Errorf("daemon event outbox watermark for %q is behind entries", sessionID)
		}
	}
	return nil
}

func cloneEventOutboxDisk(src eventOutboxDisk) eventOutboxDisk {
	dst := eventOutboxDisk{
		Version:        src.Version,
		Epoch:          src.Epoch,
		MachineID:      src.MachineID,
		NextSessionSeq: make(map[string]int64, len(src.NextSessionSeq)),
		Entries:        make([]eventOutboxEntry, len(src.Entries)),
	}
	for key, value := range src.NextSessionSeq {
		dst.NextSessionSeq[key] = value
	}
	for i, entry := range src.Entries {
		dst.Entries[i] = entry
		dst.Entries[i].Frame.Payload = append(json.RawMessage(nil), entry.Frame.Payload...)
	}
	return dst
}

// The reserved descriptor is only a bounded recovery attempt, not a durability guarantee.
func (o *eventOutbox) persistAtomic(disk eventOutboxDisk) error {
	err := o.persistAtomicOnce(disk)
	if err != nil && o.FatalError() == nil && (errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE)) {
		if o.reserve != nil {
			_ = o.reserve.Close()
			o.reserve = nil
		}
		err = o.persistAtomicOnce(disk)
		o.reserve, _ = os.Open(os.DevNull)
	}
	return err
}
func (o *eventOutbox) persistAtomicOnce(disk eventOutboxDisk) error {
	if err := o.FatalError(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(o.path), 0o700); err != nil {
		return fmt.Errorf("create daemon event outbox dir: %w", err)
	}
	payload, err := json.Marshal(disk)
	if err != nil {
		return err
	}
	if len(payload) > daemonEventOutboxMaxBytes {
		return errors.New("daemon event outbox exceeds hard size bound")
	}
	tmp, err := os.CreateTemp(filepath.Dir(o.path), ".event-outbox-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := replaceEventOutboxFile(tmpName, o.path); err != nil {
		return err
	}
	syncDirectory := o.syncDirectory
	if syncDirectory == nil {
		syncDirectory = syncEventOutboxDirectory
	}
	if err := syncDirectory(filepath.Dir(o.path)); err != nil {
		// rename already replaced the target, so returning an ordinary retryable error would leave
		// memory on the old state while disk may contain the new identity. Re-read the exact target:
		// matching bytes mean this process can acknowledge the commit; any mismatch is fail-stop.
		if verifyErr := verifyEventOutboxTarget(o.path, payload); verifyErr == nil {
			return nil
		} else {
			fatal := fmt.Errorf("daemon event outbox commit uncertain after rename: sync=%v verify=%w", err, verifyErr)
			o.mu.Lock()
			o.fatalErr = fatal
			o.mu.Unlock()
			return fatal
		}
	}
	return nil
}

func verifyEventOutboxTarget(path string, expected []byte) error {
	info, err := os.Lstat(path) //nolint:gosec // fixed daemon config-derived journal path
	if err != nil || !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > daemonEventOutboxMaxBytes {
		return errors.New("target is not a bounded regular file")
	}
	file, err := os.Open(path) //nolint:gosec // identity checked before and after open
	if err != nil {
		return err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return errors.New("target changed identity while verifying")
	}
	actual, err := io.ReadAll(io.LimitReader(file, daemonEventOutboxMaxBytes+1))
	if err != nil || len(actual) > daemonEventOutboxMaxBytes {
		return errors.New("target read failed or exceeded size bound")
	}
	if !bytes.Equal(actual, expected) {
		return errors.New("target bytes do not match attempted commit")
	}
	return nil
}

func isCriticalDaemonEvent(typ wire.Type) bool {
	return isTurnArbiterEvent(typ) || typ == wire.TypeDaemonRestartResult || typ == wire.TypeSessionUsage || typ == wire.TypeSessionUsageSummary || typ == wire.TypeSessionRuntimeOptions ||
		typ == wire.TypeSessionEffortState || typ == wire.TypeSessionMCPState ||
		typ == wire.TypeSessionStarted || typ == wire.TypeSessionReady || typ == wire.TypeTurnDone || typ == wire.TypeSessionDone
}

func criticalDaemonEventSessionID(frame wire.Frame) (string, error) {
	switch frame.Type {
	case wire.TypeDaemonRestartResult:
		var result wire.DaemonRestartResult
		if err := frame.Decode(&result); err != nil {
			return "", err
		}
		if result.RequestID == "" || len(result.RequestID) > 64 {
			return "", errors.New("invalid restart request")
		}
		if _, err := time.Parse(time.RFC3339Nano, result.StartedAt); err != nil {
			return "", err
		}
		switch result.Status {
		case "accepted", "draining", "exiting", "rejected", "canceled":
		default:
			return "", errors.New("invalid restart phase")
		}
		return "\x00restart:" + result.RequestID + "\x00" + result.StartedAt, nil
	case wire.TypeSessionUsageSummary:
		var event wire.SessionUsageReport
		if err := frame.Decode(&event); err != nil {
			return "", err
		}
		if event.SessionID == "" || !event.Final || event.At.IsZero() {
			return "", errors.New("invalid final usage summary")
		}
		return event.SessionID, nil
	case wire.TypeSessionUsage:
		var event wire.SessionUsage
		if err := frame.Decode(&event); err != nil {
			return "", err
		}
		if event.SessionID == "" {
			return "", errors.New("session.usage has no session id")
		}
		return event.SessionID, nil
	case wire.TypeSessionReady:
		var event wire.SessionReady
		if err := frame.Decode(&event); err != nil {
			return "", err
		}
		if event.SessionID == "" {
			return "", errors.New("session.ready has no session id")
		}
		return event.SessionID, nil
	case wire.TypeSessionRuntimeOptions:
		var event wire.SessionRuntimeOptions
		if err := frame.Decode(&event); err != nil {
			return "", err
		}
		if event.SessionID == "" {
			return "", errors.New("session.runtime_options has no session id")
		}
		return event.SessionID, nil
	case wire.TypeSessionEffortState:
		var event wire.SessionEffortState
		if err := frame.Decode(&event); err != nil {
			return "", err
		}
		if event.SessionID == "" {
			return "", errors.New("session.effort_state has no session id")
		}
		return event.SessionID, nil
	case wire.TypeSessionMCPState:
		var event wire.SessionMCPState
		if err := frame.Decode(&event); err != nil {
			return "", err
		}
		if event.SessionID == "" {
			return "", errors.New("session.mcp_state has no session id")
		}
		return event.SessionID, nil
	case wire.TypeSessionStarted:
		var started wire.SessionStarted
		if err := frame.Decode(&started); err != nil {
			return "", err
		}
		if started.SessionID == "" {
			return "", errors.New("session.started has no session id")
		}
		return started.SessionID, nil
	case wire.TypeTurnStarted:
		return turnArbiterEventSessionID(frame)
	case wire.TypeTurnDone:
		var done wire.TurnDone
		if err := frame.Decode(&done); err != nil {
			return "", err
		}
		if done.SessionID == "" {
			return "", errors.New("turn.done has no session id")
		}
		return done.SessionID, nil
	case wire.TypeSessionDone:
		var done wire.SessionDone
		if err := frame.Decode(&done); err != nil {
			return "", err
		}
		if done.SessionID == "" {
			return "", errors.New("session.done has no session id")
		}
		return done.SessionID, nil
	default:
		return "", fmt.Errorf("event %q is not a reliable daemon outcome", frame.Type)
	}
}

// marshalDaemonEventForLimit models relay canonicalization: relay replaces MachineID with an
// authenticated value whose protocol validator permits at most 64 bytes and clears Seq. Reserving
// that maximum here guarantees every accepted outbox entry remains acceptable after relay fills it.
func marshalDaemonEventForLimit(frame wire.Frame) ([]byte, error) {
	canonical := frame
	canonical.MachineID = strings.Repeat("m", 64)
	canonical.Seq = 0
	raw, err := json.Marshal(canonical)
	if err != nil {
		return nil, err
	}
	if len(raw) > wire.DaemonEventFrameMaxBytes {
		return nil, fmt.Errorf("reliable daemon event exceeds %d-byte limit", wire.DaemonEventFrameMaxBytes)
	}
	return raw, nil
}

// normalizeCriticalDaemonEvent keeps authoritative routing/order/usage fields intact and trims
// only the optional human-readable Message when needed. If the frame without Message still cannot
// fit, it is rejected before persistence so it can never poison the per-session FIFO.
func normalizeCriticalDaemonEvent(frame wire.Frame) (wire.Frame, error) {
	if _, err := marshalDaemonEventForLimit(frame); err == nil {
		return frame, nil
	} else if frame.Type == wire.TypeSessionStarted {
		// Every SessionStarted field is needed to reconstruct a relay session after a crash; unlike
		// done.Message there is no optional free-form result body that is safe to truncate.
		return wire.Frame{}, err
	}
	var original string
	withMessage := func(message string) (wire.Frame, error) {
		candidate := frame
		switch frame.Type {
		case wire.TypeTurnDone:
			var done wire.TurnDone
			if err := frame.Decode(&done); err != nil {
				return wire.Frame{}, err
			}
			original = done.Message
			done.Message = message
			raw, err := json.Marshal(done)
			if err != nil {
				return wire.Frame{}, err
			}
			candidate.Payload = raw
		case wire.TypeSessionDone:
			var done wire.SessionDone
			if err := frame.Decode(&done); err != nil {
				return wire.Frame{}, err
			}
			original = done.Message
			done.Message = message
			raw, err := json.Marshal(done)
			if err != nil {
				return wire.Frame{}, err
			}
			candidate.Payload = raw
		default:
			return wire.Frame{}, fmt.Errorf("event %q is not a reliable daemon outcome", frame.Type)
		}
		return candidate, nil
	}

	empty, err := withMessage("")
	if err != nil {
		return wire.Frame{}, err
	}
	if _, err := marshalDaemonEventForLimit(empty); err != nil {
		return wire.Frame{}, fmt.Errorf("reliable daemon event cannot fit after dropping optional message: %w", err)
	}
	if original == "" {
		return empty, nil
	}

	best := empty
	low, high := 0, len(original)
	for low <= high {
		mid := low + (high-low)/2
		cut := mid
		if cut < len(original) {
			for cut > 0 && !utf8.RuneStart(original[cut]) {
				cut--
			}
		}
		candidate, buildErr := withMessage(original[:cut])
		if buildErr != nil {
			return wire.Frame{}, buildErr
		}
		if _, sizeErr := marshalDaemonEventForLimit(candidate); sizeErr == nil {
			best = candidate
			low = mid + 1
		} else {
			high = cut - 1
		}
	}
	return best, nil
}

func newEventDeliveryID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// Enqueue durably commits one P0 event before making it visible to the send pump. Its return value
// is the exact persisted frame. On any write/fsync/rename failure neither the entry nor its
// per-session sequence watermark is consumed.
func (o *eventOutbox) Enqueue(frame wire.Frame) (wire.Frame, error) {
	frames, err := o.EnqueueBatch(frame)
	if err != nil {
		return wire.Frame{}, err
	}
	return frames[0], nil
}

// EnqueueBatch commits one state transition, including a drain superseded by now,
// atomically. A failed write consumes neither identities nor any phase watermark.
func (o *eventOutbox) EnqueueBatch(frames ...wire.Frame) ([]wire.Frame, error) {
	return o.enqueueBatch(false, frames...)
}

func (o *eventOutbox) enqueueBatch(hold bool, frames ...wire.Frame) ([]wire.Frame, error) {
	o.commitMu.Lock()
	defer o.commitMu.Unlock()
	if err := o.FatalError(); err != nil {
		return nil, err
	}
	next := cloneEventOutboxDisk(o.diskSnapshot())
	stored := make([]wire.Frame, 0, len(frames))
	for _, frame := range frames {
		frame = secretEgressFrame(frame, secretExitEventOutbox)
		key, err := criticalDaemonEventSessionID(frame)
		if err != nil {
			return nil, err
		}
		deliveryID, err := newEventDeliveryID()
		if err != nil {
			return nil, err
		}
		watermark := next.NextSessionSeq[key]
		if watermark < 0 || watermark == math.MaxInt64 {
			return nil, errors.New("daemon event outbox sequence exhausted")
		}
		frame.DeliveryID, frame.SessionSeq = deliveryID, watermark+1
		frame.OutboxEpoch = ""
		if o.epochEnabled && !o.epochPending {
			frame.OutboxEpoch = next.Epoch
		}
		frame.Payload = append(json.RawMessage(nil), frame.Payload...)
		frame, err = normalizeCriticalDaemonEvent(frame)
		if err != nil {
			return nil, err
		}
		next.NextSessionSeq[key] = frame.SessionSeq
		entry := eventOutboxEntry{SessionID: key, Frame: frame}
		if frame.Type == wire.TypeDaemonRestartResult {
			entry.SessionID = ""
			entry.RestartStream = key
		}
		next.Entries = append(next.Entries, entry)
		stored = append(stored, frame)
	}
	if err := o.persistCommit(next); err != nil {
		return nil, err
	}
	o.mu.Lock()
	if hold {
		if o.unpublished == nil {
			o.unpublished = make(map[string]struct{})
		}
		for _, frame := range stored {
			o.unpublished[frame.DeliveryID] = struct{}{}
		}
	}
	o.publishDiskLocked(next)
	o.mu.Unlock()
	return stored, nil
}

func (o *eventOutbox) publish(frames []wire.Frame) {
	o.mu.Lock()
	for _, frame := range frames {
		delete(o.unpublished, frame.DeliveryID)
	}
	o.mu.Unlock()
}

// diskSnapshot is immutable for readers. A commit clones it before making changes.
func (o *eventOutbox) diskSnapshot() eventOutboxDisk {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.disk
}

func (o *eventOutbox) persistCommit(next eventOutboxDisk) error {
	started := time.Now()
	o.commitSince.Store(started.UnixNano())
	defer func() {
		o.lastCommitMs.Store(time.Since(started).Milliseconds())
		o.commitSince.Store(0)
	}()
	return o.persist(next)
}

func (e eventOutboxEntry) streamKey() string {
	if e.RestartStream != "" {
		return e.RestartStream
	}
	return e.SessionID
}

// Snapshot includes sent-but-unacknowledged frames. Never truncate into a false absence proof.
func (o *eventOutbox) RestartPendingSnapshot() wire.DaemonRestartOutbox {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := wire.DaemonRestartOutbox{RestartOutboxKnown: o.fatalErr == nil, RestartOutboxPending: []wire.RestartOutboxPending{}}
	seen := map[string]bool{}
	for _, e := range o.disk.Entries {
		if e.Frame.Type != wire.TypeDaemonRestartResult || seen[e.streamKey()] {
			continue
		}
		var v wire.DaemonRestartResult
		if e.Frame.Decode(&v) != nil {
			return wire.DaemonRestartOutbox{}
		}
		seen[e.streamKey()] = true
		if len(seen) > wire.RestartOutboxMaxPending {
			return wire.DaemonRestartOutbox{}
		}
		out.RestartOutboxPending = append(out.RestartOutboxPending, wire.RestartOutboxPending{RequestID: v.RequestID, StartedAt: v.StartedAt})
	}
	return out
}

// Next picks the first not-yet-sent event for one session, rotating sessions after every pick.
// This preserves FIFO inside a session while preventing a long-running session's backlog from
// starving a short session's terminal event.
func (o *eventOutbox) nextEligible(epoch uint64, allowRestart bool, allowUsage ...bool) (wire.Frame, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if epoch == 0 || o.fatalErr != nil || len(o.disk.Entries) == 0 {
		return wire.Frame{}, false
	}
	inFlight := 0
	for _, sent := range o.sentEpoch {
		if sent == epoch {
			inFlight++
		}
	}
	// First determine the physical oldest entry of every session. If that entry was already
	// sent in this epoch, the whole session is blocked until its ACK durably deletes it. Skipping
	// it and selecting the second entry would let session.done overtake an unacked turn.done at
	// the relay apply boundary.
	first := make(map[string]int)
	for i, entry := range o.disk.Entries {
		if _, exists := first[entry.streamKey()]; !exists {
			first[entry.streamKey()] = i
		}
	}
	eligible := make(map[string]int, len(first))
	for sessionID, index := range first {
		entry := o.disk.Entries[index]
		if entry.Frame.Type == wire.TypeSessionUsageSummary && len(allowUsage) > 0 && !allowUsage[0] {
			continue
		}
		if entry.Frame.Type == wire.TypeDaemonRestartResult && !allowRestart {
			continue
		}
		id := entry.Frame.DeliveryID
		if _, held := o.unpublished[id]; held {
			continue
		}
		sent := o.sentEpoch[id] == epoch
		if !sent && inFlight < eventOutboxMaxInFlight ||
			sent && entry.Frame.Type == wire.TypeDaemonRestartResult && time.Since(o.restartSentAt[id]) >= time.Second {
			eligible[sessionID] = index
		}
	}
	if len(eligible) == 0 {
		return wire.Frame{}, false
	}
	sessions := make([]string, 0, len(eligible))
	for sessionID := range eligible {
		sessions = append(sessions, sessionID)
	}
	// Stable sorting makes restart/reconnect replay deterministic. rrCursor still rotates the
	// starting session after each successful pick.
	sort.Strings(sessions)
	start := o.rrCursor % len(sessions)
	sessionID := sessions[start]
	o.rrCursor = (start + 1) % len(sessions)
	frame := o.disk.Entries[eligible[sessionID]].Frame
	frame.Payload = append(json.RawMessage(nil), frame.Payload...)
	return frame, true
}

func (o *eventOutbox) MarkSent(deliveryID string, epoch uint64) {
	if deliveryID == "" || epoch == 0 {
		return
	}
	o.mu.Lock()
	// ACK may win the read-pump race immediately after the writer selected this frame. Never
	// resurrect process-local bookkeeping for an entry already durably removed.
	for _, entry := range o.disk.Entries {
		if entry.Frame.DeliveryID == deliveryID {
			o.sentEpoch[deliveryID] = epoch
			if o.restartSentAt == nil {
				o.restartSentAt = map[string]time.Time{}
			}
			o.restartSentAt[deliveryID] = time.Now()
			break
		}
	}
	o.mu.Unlock()
}

// Ack durably removes a delivered entry. Unknown/duplicate ACKs are intentionally idempotent.
func (o *eventOutbox) Ack(deliveryID string) error {
	if deliveryID == "" {
		return nil
	}
	o.commitMu.Lock()
	defer o.commitMu.Unlock()
	if err := o.FatalError(); err != nil {
		return err
	}
	current := o.diskSnapshot()
	for index, entry := range current.Entries {
		if entry.Frame.DeliveryID == deliveryID {
			next := cloneEventOutboxDisk(current)
			next.Entries = slices.Delete(next.Entries, index, index+1)
			return o.persistOutboxConsumption(next, []eventOutboxEntry{entry})
		}
	}
	return nil
}

func (o *eventOutbox) Len() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.disk.Entries)
}

func (o *eventOutbox) hasUsageSummary(native, epoch string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, entry := range o.disk.Entries {
		if entry.Frame.Type != wire.TypeSessionUsageSummary {
			continue
		}
		var report wire.SessionUsageReport
		if entry.Frame.Decode(&report) == nil && report.NativeSessionID == native && report.LedgerEpoch == epoch {
			return true
		}
	}
	return false
}

func (o *eventOutbox) Has(deliveryID string) bool {
	if deliveryID == "" {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, entry := range o.disk.Entries {
		if entry.Frame.DeliveryID == deliveryID {
			return true
		}
	}
	return false
}

func (o *eventOutbox) EventType(deliveryID string) (wire.Type, bool) {
	if deliveryID == "" {
		return "", false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, entry := range o.disk.Entries {
		if entry.Frame.DeliveryID == deliveryID {
			return entry.Frame.Type, true
		}
	}
	return "", false
}

func (o *eventOutbox) MarkStartCommitted(deliveryID string) error {
	if deliveryID == "" {
		return errors.New("cannot commit an empty session start delivery id")
	}
	o.commitMu.Lock()
	defer o.commitMu.Unlock()
	if err := o.FatalError(); err != nil {
		return err
	}
	current := o.diskSnapshot()
	index := -1
	for i, entry := range current.Entries {
		if entry.Frame.DeliveryID == deliveryID {
			index = i
			break
		}
	}
	if index < 0 {
		return nil // ACK deletion already committed; idempotent success.
	}
	if current.Entries[index].Frame.Type != wire.TypeSessionStarted {
		return errors.New("cannot child-commit a non-start event")
	}
	if current.Entries[index].StartCommitted {
		return nil
	}
	next := cloneEventOutboxDisk(current)
	next.Entries[index].StartCommitted = true
	if err := o.persistCommit(next); err != nil {
		return err
	}
	o.mu.Lock()
	o.publishDiskLocked(next)
	o.mu.Unlock()
	return nil
}

func (o *eventOutbox) FatalError() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.fatalErr
}

// Retire permanently fail-stops this in-memory journal object. It is used when authentication
// changes machine identity: goroutines that captured the old pointer before RelayLink detached it
// must not later overwrite a newly rebound on-disk journal with stale machine-scoped state.
func (o *eventOutbox) Retire(reason error) {
	if reason == nil {
		reason = errors.New("daemon event outbox retired")
	}
	o.commitMu.Lock()
	defer o.commitMu.Unlock()
	if o.reserve != nil {
		_ = o.reserve.Close()
		o.reserve = nil
	}
	o.mu.Lock()
	if o.fatalErr == nil {
		o.fatalErr = reason
	}
	o.mu.Unlock()
}

// ReconcileOrphanStarts runs once when a daemon process first opens its journal, before any
// WebSocket can replay it. A remaining session.started is safe to retain when durable TUI state can
// restore the same session, even if the process crashed in the narrow state-upsert→StartCommitted
// window. Otherwise append a same-session done successor so replay cannot revive Running without a
// local child. StartCommitted remains useful evidence for diagnostics, but restore state is the
// authoritative crash-recovery commit record because it is persisted first.
func (o *eventOutbox) ReconcileOrphanStarts(canRestore func(string) bool, resumable []string) ([]string, error) {
	o.mu.Lock()
	latestStarted := make(map[string]int64)
	startedRun := make(map[string]string)
	latestDone := make(map[string]int64)
	for _, entry := range o.disk.Entries {
		switch entry.Frame.Type {
		case wire.TypeSessionStarted:
			if entry.Frame.SessionSeq > latestStarted[entry.SessionID] {
				latestStarted[entry.SessionID] = entry.Frame.SessionSeq
				var started wire.SessionStarted
				_ = entry.Frame.Decode(&started)
				startedRun[entry.SessionID] = started.RunID
			}
		case wire.TypeSessionDone:
			if entry.Frame.SessionSeq > latestDone[entry.SessionID] {
				latestDone[entry.SessionID] = entry.Frame.SessionSeq
			}
		}
	}
	o.mu.Unlock()

	var orphaned []string
	for sessionID, startedSeq := range latestStarted {
		if latestDone[sessionID] < startedSeq && !(canRestore != nil && canRestore(sessionID)) {
			orphaned = append(orphaned, sessionID)
		}
	}
	sort.Strings(orphaned)
	for _, sessionID := range orphaned {
		frame, err := wire.NewFrame(wire.TypeSessionDone, wire.SessionDone{
			SessionID: sessionID,
			RunID:     startedRun[sessionID],
			Code:      "daemon_restart_before_start_commit",
			Message:   "daemon restarted before the local session process was durably committed",
			Resumable: slices.Contains(resumable, sessionID),
		})
		if err != nil {
			return nil, err
		}
		if _, err := o.Enqueue(frame); err != nil {
			return nil, fmt.Errorf("reconcile orphan session start %q: %w", sessionID, err)
		}
	}
	return orphaned, nil
}

func (o *eventOutbox) restartReceiptForWarning(deliveryID string) (wire.DaemonRestartResult, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, entry := range o.disk.Entries {
		if entry.Frame.DeliveryID == deliveryID && entry.Frame.Type == wire.TypeDaemonRestartResult {
			var result wire.DaemonRestartResult
			err := entry.Frame.Decode(&result)
			return result, err == nil
		}
	}
	return wire.DaemonRestartResult{}, false
}
