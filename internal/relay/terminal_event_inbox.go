package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/wire"
)

const (
	terminalInboxPending    = "pending"
	terminalInboxBarrier    = "barrier"
	terminalInboxProcessing = "processing"
	terminalInboxApplied    = "applied"
	terminalInboxDead       = "dead"

	// daemon outbox 与 relay inbox 必须共用一份 wire 上限，避免发送端可落盘而接收端
	// 永久拒绝的 poison entry。
	terminalInboxFrameMaxBytes = wire.DaemonEventFrameMaxBytes
)

var terminalInboxLease = 30 * time.Second

var errTerminalInboxLeaseLost = errors.New("terminal event inbox lease lost")

// Busy is retryable without ACK or disconnect: a MySQL lock conflict or the caller's deadline.
var errTerminalInboxClaimBusy = errors.New("terminal inbox claim busy")

// session.started 同步栅栏的等待码（F-AGY3 §4.2）。等待不是失败：不关连接、不发确认。
const (
	terminalInboxWaitPredecessor = "predecessor" // 同会话 seq 更小的事件仍是 barrier/pending/processing
	terminalInboxWaitLeased      = "leased"      // 本行正被另一处持租约处理
	terminalInboxWaitLock        = "lock"        // 抢占遇到锁冲突（1205/1213/3572/3024/超时）
	terminalInboxWaitStore       = "store"       // 抢占或 lookup 遇到其它库错误，或 lookup 读不到本行
	terminalInboxWaitApplyRetry  = "apply_retry" // apply 返回非永久错误，行已按退避放回 barrier
)

// terminalInboxClaim 是 ClaimDelivery 的结果。Claimed=false 且 Wait="" 表示本行已结束
// （applied/dead）或不存在，由调用方 lookup 分辨。
type terminalInboxClaim struct {
	Claimed       bool
	Wait          string
	BlockerSeq    int64
	BlockerType   wire.Type
	BlockerStatus string
}

func terminalLeaseClaimOwner(instance string) string {
	return instance + ":" + uuid.NewString()
}

// TerminalInboxEvent 是 daemon 磁盘 outbox 与 relay 幂等应用之间的持久信封。
// Frame 保存 daemon 原始 P0 终态帧；PayloadSHA 用来区分合法重投与 deliveryId 冲突。
type TerminalInboxEvent struct {
	MachineID   string
	DeliveryID  string
	SessionID   string
	OutboxEpoch string
	SessionSeq  int64
	Type        wire.Type
	Frame       wire.Frame
	PayloadSHA  string
	Status      string
	Attempts    int
	AvailableAt time.Time
	LeaseOwner  string
	LeaseUntil  time.Time
	LastError   string
	ReceivedAt  time.Time
	UpdatedAt   time.Time
	AppliedAt   *time.Time
}

type terminalInboxPutResult int

const (
	terminalInboxAccepted terminalInboxPutResult = iota + 1
	terminalInboxDuplicate
	terminalInboxConflict
)

type terminalInboxCounts struct {
	Pending int64
	Applied int64
	Dead    int64
	Total   int64
}

// TerminalEventInbox 的 Put 是 ACK 边界：只有 Put 返回 accepted/duplicate 后 relay 才能 ACK。
// ClaimReady 只返回每个 machine+session 最早的未应用 sessionSeq，因而同会话 FIFO；其他
// 会话的候选互不等待，避免一条坏事件造成全局 head-of-line blocking。
type TerminalEventInbox interface {
	// Durable 决定 relay 能否在 hello.ack 宣告 ACK 能力。内存 fallback 必须返回 false，
	// 否则 ACK 后 relay 重启会丢 inbox，而 daemon 已删本机 outbox。
	Durable() bool
	// LookupDelivery 在会话来源守门前识别已经 durable 接管的重投。session 在 ACK
	// 丢失后可能已被用户删除；这时同摘要 delivery 仍必须重 ACK，不能把 daemon
	// outbox 的队首变成永久 poison。不存在返回 (nil,nil)。
	LookupDelivery(ctx context.Context, machineID, deliveryID string) (*TerminalInboxEvent, error)
	Put(ctx context.Context, event TerminalInboxEvent) (terminalInboxPutResult, error)
	ClaimReady(ctx context.Context, worker string, now time.Time, lease time.Duration) (*TerminalInboxEvent, error)
	ClaimDelivery(ctx context.Context, machineID, deliveryID, worker string, now time.Time, lease time.Duration) (terminalInboxClaim, error)
	RenewLease(ctx context.Context, machineID, deliveryID, worker string, now time.Time, lease time.Duration) error
	MarkApplied(ctx context.Context, machineID, deliveryID, worker string, now time.Time) error
	MarkDead(ctx context.Context, machineID, deliveryID, worker, reason string, now time.Time) error
	Release(ctx context.Context, machineID, deliveryID, worker, reason string, retryAt time.Time) error
	// ReleaseBarrier 只用于 session.started：持租约者把行放回 barrier，retryAt 后才允许
	// 后台 worker 再抢；非持有者返回 errTerminalInboxLeaseLost。
	ReleaseBarrier(ctx context.Context, machineID, deliveryID, worker, reason string, retryAt time.Time) error
	PendingCount(ctx context.Context) (int64, error)
	StalePendingCount(ctx context.Context, before time.Time) (int64, error)
	Counts(ctx context.Context) (terminalInboxCounts, error)
	Prune(ctx context.Context, appliedBefore, deadBefore time.Time, limit int) (int64, error)
}

func terminalEventAckNegotiated(daemonCaps []string, inbox TerminalEventInbox) bool {
	return inbox != nil && inbox.Durable() && wire.HasCap(daemonCaps, wire.CapDaemonEventAck)
}

func terminalEventSessionID(frame wire.Frame) (string, error) {
	var sessionID string
	switch frame.Type {
	case wire.TypeSessionUsageSummary:
		id, err := usageSummarySessionIDUS(frame)
		if err != nil {
			return "", err
		}
		sessionID = id
	case wire.TypeSessionUsage:
		var event wire.SessionUsage
		if err := frame.Decode(&event); err != nil {
			return "", err
		}
		if event.SessionID == "" {
			return "", errors.New("session.usage has no session id")
		}
		sessionID = event.SessionID
	case wire.TypeSessionReady:
		var event wire.SessionReady
		if err := frame.Decode(&event); err != nil {
			return "", err
		}
		sessionID = event.SessionID
	case wire.TypeSessionRuntimeOptions:
		var event wire.SessionRuntimeOptions
		if err := frame.Decode(&event); err != nil {
			return "", err
		}
		sessionID = event.SessionID
	case wire.TypeSessionEffortState:
		var event wire.SessionEffortState
		if err := frame.Decode(&event); err != nil {
			return "", err
		}
		sessionID = event.SessionID
	case wire.TypeSessionMCPState:
		var event wire.SessionMCPState
		if err := frame.Decode(&event); err != nil {
			return "", err
		}
		sessionID = event.SessionID
	case wire.TypeSessionStarted:
		var event wire.SessionStarted
		if err := frame.Decode(&event); err != nil {
			return "", fmt.Errorf("decode session.started: %w", err)
		}
		sessionID = event.SessionID
	case wire.TypeTurnStarted:
		return turnArbiterEventSessionID(frame)
	case wire.TypeTurnDone:
		var event wire.TurnDone
		if err := frame.Decode(&event); err != nil {
			return "", fmt.Errorf("decode turn.done: %w", err)
		}
		sessionID = event.SessionID
	case wire.TypeSessionDone:
		var event wire.SessionDone
		if err := frame.Decode(&event); err != nil {
			return "", fmt.Errorf("decode session.done: %w", err)
		}
		sessionID = event.SessionID
	default:
		return "", fmt.Errorf("unsupported reliable terminal event %q", frame.Type)
	}
	if sessionID == "" || strings.TrimSpace(sessionID) != sessionID {
		return "", errors.New("non-canonical sessionId")
	}
	return sessionID, nil
}

func newTerminalInboxEvent(machineID string, frame wire.Frame, now time.Time) (TerminalInboxEvent, error) {
	machineID = strings.TrimSpace(machineID)
	if machineID == "" || len(machineID) > 191 {
		return TerminalInboxEvent{}, errors.New("invalid machineId")
	}
	if frame.DeliveryID == "" || strings.TrimSpace(frame.DeliveryID) != frame.DeliveryID || len(frame.DeliveryID) > 191 {
		return TerminalInboxEvent{}, errors.New("invalid deliveryId")
	}
	if !validTerminalOutboxEpoch(frame.OutboxEpoch) {
		return TerminalInboxEvent{}, errors.New("invalid outboxEpoch")
	}
	if frame.SessionSeq <= 0 {
		return TerminalInboxEvent{}, errors.New("invalid sessionSeq")
	}
	sessionID, err := terminalEventSessionID(frame)
	if err != nil {
		return TerminalInboxEvent{}, err
	}
	if len(sessionID) > 191 {
		return TerminalInboxEvent{}, errors.New("sessionId too long")
	}
	if frame.Type == wire.TypeSessionStarted {
		var started wire.SessionStarted
		if err := frame.Decode(&started); err != nil {
			return TerminalInboxEvent{}, err
		}
		started.MachineID = machineID // 鉴权连接身份覆盖 payload 自报值。
		normalized, err := wire.NewFrame(wire.TypeSessionStarted, started)
		if err != nil {
			return TerminalInboxEvent{}, err
		}
		normalized.DeliveryID = frame.DeliveryID
		normalized.SessionSeq = frame.SessionSeq
		normalized.OutboxEpoch = frame.OutboxEpoch
		frame = normalized
	}
	// 连接鉴权身份覆盖 daemon 自报 machineId；该规范帧同时用于摘要与后续持久应用。
	frame.MachineID = machineID
	frame.Seq = 0
	canonical, err := json.Marshal(frame)
	if err != nil {
		return TerminalInboxEvent{}, fmt.Errorf("marshal reliable terminal event: %w", err)
	}
	if len(canonical) > terminalInboxFrameMaxBytes {
		return TerminalInboxEvent{}, fmt.Errorf("reliable terminal event exceeds %d-byte limit", terminalInboxFrameMaxBytes)
	}
	sum := sha256.Sum256(canonical)
	status := terminalInboxPending
	availableAt := now
	if frame.Type == wire.TypeSessionStarted {
		// started 的 ACK 同时是 daemon “可开始输出”栅栏；ingress 同步等待至多
		// terminalInboxBarrierBusyBudget，过了这段时间才由后台 worker 接手结掉并主动确认。
		status = terminalInboxBarrier
		availableAt = now.Add(terminalInboxBarrierBusyBudget)
	}
	return TerminalInboxEvent{
		MachineID: machineID, DeliveryID: frame.DeliveryID, SessionID: sessionID,
		OutboxEpoch: frame.OutboxEpoch, SessionSeq: frame.SessionSeq, Type: frame.Type, Frame: frame,
		PayloadSHA: hex.EncodeToString(sum[:]), Status: status,
		AvailableAt: availableAt, ReceivedAt: now, UpdatedAt: now,
	}, nil
}

func sameTerminalInboxEnvelope(left, right TerminalInboxEvent) bool {
	return left.MachineID == right.MachineID && left.DeliveryID == right.DeliveryID &&
		left.SessionID == right.SessionID && left.OutboxEpoch == right.OutboxEpoch && left.SessionSeq == right.SessionSeq &&
		left.Type == right.Type && left.PayloadSHA == right.PayloadSHA
}

// memTerminalEventInbox 是无 DSN 时的有界于进程生命周期的诚实 fallback。它实现与 MySQL
// 相同的幂等、FIFO 与 lease 语义，便于单测；relay 重启可靠性只由 MySQL 实现提供。
type memTerminalEventInbox struct {
	mu     sync.Mutex
	events map[string]*TerminalInboxEvent
}

func newMemTerminalEventInbox() *memTerminalEventInbox {
	return &memTerminalEventInbox{events: make(map[string]*TerminalInboxEvent)}
}

func (*memTerminalEventInbox) Durable() bool { return false }

func terminalInboxKey(machineID, deliveryID string) string { return machineID + "\x00" + deliveryID }

func cloneTerminalInboxEvent(in *TerminalInboxEvent) *TerminalInboxEvent {
	if in == nil {
		return nil
	}
	out := *in
	out.Frame.Payload = append([]byte(nil), in.Frame.Payload...)
	return &out
}

func (m *memTerminalEventInbox) LookupDelivery(_ context.Context, machineID, deliveryID string) (*TerminalInboxEvent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return cloneTerminalInboxEvent(m.events[terminalInboxKey(machineID, deliveryID)]), nil
}

func (m *memTerminalEventInbox) Put(_ context.Context, event TerminalInboxEvent) (terminalInboxPutResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := terminalInboxKey(event.MachineID, event.DeliveryID)
	if existing := m.events[key]; existing != nil {
		if sameTerminalInboxEnvelope(*existing, event) {
			return terminalInboxDuplicate, nil
		}
		return terminalInboxConflict, nil
	}
	for _, existing := range m.events {
		if existing.MachineID == event.MachineID && existing.SessionID == event.SessionID &&
			existing.OutboxEpoch == event.OutboxEpoch && existing.SessionSeq == event.SessionSeq {
			return terminalInboxConflict, nil
		}
	}
	cp := cloneTerminalInboxEvent(&event)
	if cp.Status == terminalInboxDead {
		// Identity-rotation quarantine enters Put already terminal, so it never passes
		// through MarkDead.  Keep only envelope columns + the precomputed hash here as
		// well; otherwise a lifetime tombstone would retain workspace/message payloads.
		cp.Frame = wire.Frame{}
	}
	m.events[key] = cp
	return terminalInboxAccepted, nil
}

func terminalInboxEarlier(left, right *TerminalInboxEvent) bool {
	if left.MachineID != right.MachineID || left.SessionID != right.SessionID ||
		(left.Status != terminalInboxBarrier && left.Status != terminalInboxPending && left.Status != terminalInboxProcessing) {
		return false
	}
	if left.SessionSeq != right.SessionSeq {
		return left.SessionSeq < right.SessionSeq
	}
	return left.DeliveryID < right.DeliveryID
}

func terminalInboxClaimable(event *TerminalInboxEvent, now time.Time) bool {
	return (event.Status == terminalInboxPending && !event.AvailableAt.After(now)) ||
		(event.Status == terminalInboxProcessing && !event.LeaseUntil.After(now))
}

// terminalInboxWorkerClaimable 额外放行过了同步等待期的 barrier 行，由 worker 结掉（F-AGY3 P2）。
func terminalInboxWorkerClaimable(event *TerminalInboxEvent, now time.Time) bool {
	return terminalInboxClaimable(event, now) ||
		(event.Status == terminalInboxBarrier && !event.AvailableAt.After(now))
}

func (m *memTerminalEventInbox) ClaimReady(_ context.Context, worker string, now time.Time, lease time.Duration) (*TerminalInboxEvent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var best *TerminalInboxEvent
	for _, event := range m.events {
		if !terminalInboxWorkerClaimable(event, now) {
			continue
		}
		blocked := false
		for _, earlier := range m.events {
			if terminalInboxEarlier(earlier, event) {
				blocked = true
				break
			}
		}
		if blocked {
			continue
		}
		if best == nil || event.ReceivedAt.Before(best.ReceivedAt) ||
			(event.ReceivedAt.Equal(best.ReceivedAt) && event.DeliveryID < best.DeliveryID) {
			best = event
		}
	}
	if best == nil {
		return nil, nil
	}
	best.Status = terminalInboxProcessing
	best.Attempts++
	best.LeaseOwner = worker
	best.LeaseUntil = now.Add(lease)
	best.UpdatedAt = now
	return cloneTerminalInboxEvent(best), nil
}

func (m *memTerminalEventInbox) ClaimDelivery(_ context.Context, machineID, deliveryID, worker string, now time.Time, lease time.Duration) (terminalInboxClaim, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	event := m.events[terminalInboxKey(machineID, deliveryID)]
	if event == nil {
		return terminalInboxClaim{}, nil
	}
	if event.Status == terminalInboxProcessing && event.LeaseUntil.After(now) {
		return terminalInboxClaim{Wait: terminalInboxWaitLeased}, nil
	}
	if event.Status != terminalInboxBarrier && !terminalInboxClaimable(event, now) {
		return terminalInboxClaim{}, nil
	}
	var blocker *TerminalInboxEvent
	for _, earlier := range m.events {
		if terminalInboxEarlier(earlier, event) && (blocker == nil || earlier.SessionSeq < blocker.SessionSeq) {
			blocker = earlier
		}
	}
	if blocker != nil {
		return terminalInboxClaim{Wait: terminalInboxWaitPredecessor, BlockerSeq: blocker.SessionSeq,
			BlockerType: blocker.Type, BlockerStatus: blocker.Status}, nil
	}
	event.Status = terminalInboxProcessing
	event.Attempts++
	event.LeaseOwner = worker
	event.LeaseUntil = now.Add(lease)
	event.UpdatedAt = now
	return terminalInboxClaim{Claimed: true}, nil
}

func (m *memTerminalEventInbox) RenewLease(_ context.Context, machineID, deliveryID, worker string, now time.Time, lease time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	event := m.events[terminalInboxKey(machineID, deliveryID)]
	if event == nil || event.Status != terminalInboxProcessing || event.LeaseOwner != worker {
		return errTerminalInboxLeaseLost
	}
	event.LeaseUntil = now.Add(lease)
	event.UpdatedAt = now
	return nil
}

func (m *memTerminalEventInbox) MarkApplied(_ context.Context, machineID, deliveryID, worker string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	event := m.events[terminalInboxKey(machineID, deliveryID)]
	if event == nil || event.Status != terminalInboxProcessing || event.LeaseOwner != worker {
		return errTerminalInboxLeaseLost
	}
	event.Status = terminalInboxApplied
	event.LeaseOwner = ""
	event.LeaseUntil = time.Time{}
	event.LastError = ""
	event.UpdatedAt = now
	event.AppliedAt = &now
	// Envelope columns + payload SHA are sufficient for lifetime replay defense.
	// Scrub workspace/message payloads so the permanent tombstone does not extend
	// transcript-sensitive data retention.
	event.Frame = wire.Frame{}
	return nil
}

func (m *memTerminalEventInbox) MarkDead(_ context.Context, machineID, deliveryID, worker, reason string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	event := m.events[terminalInboxKey(machineID, deliveryID)]
	if event == nil || event.Status != terminalInboxProcessing || event.LeaseOwner != worker {
		return errTerminalInboxLeaseLost
	}
	event.Status = terminalInboxDead
	event.LeaseOwner = ""
	event.LeaseUntil = time.Time{}
	event.LastError = reason
	event.UpdatedAt = now
	event.Frame = wire.Frame{}
	return nil
}

func (m *memTerminalEventInbox) Release(_ context.Context, machineID, deliveryID, worker, reason string, retryAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	event := m.events[terminalInboxKey(machineID, deliveryID)]
	if event == nil || event.Status != terminalInboxProcessing || event.LeaseOwner != worker {
		return errTerminalInboxLeaseLost
	}
	event.Status = terminalInboxPending
	event.LeaseOwner = ""
	event.LeaseUntil = time.Time{}
	event.LastError = reason
	event.AvailableAt = retryAt
	event.UpdatedAt = time.Now()
	return nil
}

func (m *memTerminalEventInbox) ReleaseBarrier(_ context.Context, machineID, deliveryID, worker, reason string, retryAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	event := m.events[terminalInboxKey(machineID, deliveryID)]
	if event == nil || event.Status != terminalInboxProcessing || event.LeaseOwner != worker {
		return errTerminalInboxLeaseLost
	}
	event.Status = terminalInboxBarrier
	event.LeaseOwner = ""
	event.LeaseUntil = time.Time{}
	event.LastError = reason
	event.AvailableAt = retryAt
	event.UpdatedAt = time.Now()
	return nil
}

func (m *memTerminalEventInbox) PendingCount(_ context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var count int64
	for _, event := range m.events {
		if event.Status == terminalInboxBarrier || event.Status == terminalInboxPending || event.Status == terminalInboxProcessing {
			count++
		}
	}
	return count, nil
}

func (m *memTerminalEventInbox) StalePendingCount(_ context.Context, before time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var count int64
	for _, event := range m.events {
		if (event.Status == terminalInboxBarrier || event.Status == terminalInboxPending || event.Status == terminalInboxProcessing) &&
			event.ReceivedAt.Before(before) {
			count++
		}
	}
	return count, nil
}

func (m *memTerminalEventInbox) Counts(_ context.Context) (terminalInboxCounts, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	counts := terminalInboxCounts{Total: int64(len(m.events))}
	for _, event := range m.events {
		switch event.Status {
		case terminalInboxBarrier, terminalInboxPending, terminalInboxProcessing:
			counts.Pending++
		case terminalInboxApplied:
			counts.Applied++
		case terminalInboxDead:
			counts.Dead++
		}
	}
	return counts, nil
}

func (m *memTerminalEventInbox) Prune(_ context.Context, appliedBefore, deadBefore time.Time, limit int) (int64, error) {
	// Daemon outbox entries have no sender-side expiry: if an ACK is lost, an exact or
	// adversarial replay can return after any finite receiver retention window.  Keep
	// applied/dead rows as permanent receiver tombstones until a future migration moves
	// their compact identity/hash into a dedicated lifetime ledger.
	return 0, nil
}
