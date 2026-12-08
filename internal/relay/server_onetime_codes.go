package relay

import (
	"container/list"
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/ratelimit"
)

// invalidCodeLimiter tracks only hashes that do not match any stored code.
// Binding failures for a valid code are recorded on that code's locked row.
type invalidCodeLimiter struct {
	mu      sync.Mutex
	entries map[string]invalidCodeAttempts
	now     func() time.Time
	exempt  func(string) bool
}
type invalidCodeAttempts struct {
	failures     []time.Time
	blockedUntil time.Time
}

func (l *invalidCodeLimiter) clock() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}
func (l *invalidCodeLimiter) allowed(ip string) bool {
	return l.retryAfter(ip) == 0
}

const invalidCodeBlockWindow = 10 * time.Minute

func (l *invalidCodeLimiter) retryAfter(ip string) time.Duration {
	if l.exempt != nil && l.exempt(ip) {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if ip == "" {
		return invalidCodeBlockWindow
	}
	return max(0, l.entries[ip].blockedUntil.Sub(l.clock()))
}
func (l *invalidCodeLimiter) recordUnknown(ip string) {
	if ip == "" || l.exempt != nil && l.exempt(ip) {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock()
	if l.entries == nil {
		l.entries = make(map[string]invalidCodeAttempts)
	}
	for key, item := range l.entries {
		if !item.blockedUntil.After(now) && (len(item.failures) == 0 || !item.failures[len(item.failures)-1].After(now.Add(-10*time.Minute))) {
			delete(l.entries, key)
		}
	}
	item := l.entries[ip]
	if item.blockedUntil.After(now) {
		return
	}
	recent := item.failures[:0]
	for _, at := range item.failures {
		if at.After(now.Add(-10 * time.Minute)) {
			recent = append(recent, at)
		}
	}
	item.failures = append(recent, now)
	if len(item.failures) >= 10 {
		item.failures = nil
		item.blockedUntil = now.Add(invalidCodeBlockWindow)
	}
	l.entries[ip] = item
}

type relayDeviceCodes struct {
	*codeGate
	*serverCodeStore
	online func(string) bool
	quota  func(string) (ext.EnrollQuotaNote, bool)
}

type enrollProgressLookup struct {
	limiterInit sync.Once
	limiter     *ratelimit.Keyed
	loads       keyedLock
	mu          sync.Mutex
	byHash      map[string]*list.Element
	fifo        list.List
}

type cachedEnrollProgressRow struct {
	key        string
	row        enrollProgressRow
	validUntil int64
}

func (d relayDeviceCodes) Progress(ctx context.Context, owner, code string) (ext.EnrollProgress, error) {
	lookup := &d.serverCodeStore.progress
	lookup.limiterInit.Do(func() { lookup.limiter = ratelimit.NewKeyed(60, 60) })
	if allowed, _ := lookup.limiter.Allow(owner); !allowed {
		return ext.EnrollProgress{}, ext.ErrEnrollProgressRateLimited
	}
	if !validServerCode(code) {
		return ext.EnrollProgress{}, ext.ErrEnrollProgressNotFound
	}
	row, err := d.cachedProgressRow(ctx, serverCodeHash(code))
	if errors.Is(err, sql.ErrNoRows) {
		return ext.EnrollProgress{}, ext.ErrEnrollProgressNotFound
	}
	if err != nil {
		return ext.EnrollProgress{}, err
	}
	if row.Owner != owner || row.Kind != "enroll" || row.TargetID != "pc:"+owner {
		return ext.EnrollProgress{}, ext.ErrEnrollProgressNotFound
	}
	return deriveEnrollProgress(row, d.millis(), d.online, d.quota), nil
}

func (d relayDeviceCodes) cachedProgressRow(ctx context.Context, hash string) (enrollProgressRow, error) {
	lookup := &d.serverCodeStore.progress
	unlock, err := lookup.loads.LockCtx(ctx, hash)
	if err != nil {
		return enrollProgressRow{}, err
	}
	defer unlock()
	now := d.millis()
	lookup.mu.Lock()
	if item := lookup.byHash[hash]; item != nil {
		entry := item.Value.(cachedEnrollProgressRow)
		if now < entry.validUntil {
			lookup.mu.Unlock()
			return entry.row, nil
		}
		delete(lookup.byHash, hash)
		lookup.fifo.Remove(item)
	}
	lookup.mu.Unlock()

	row, err := d.progressRow(ctx, hash)
	if err != nil {
		return enrollProgressRow{}, err
	}
	lookup.mu.Lock()
	defer lookup.mu.Unlock()
	if lookup.byHash == nil {
		lookup.byHash = make(map[string]*list.Element)
	}
	if lookup.fifo.Len() >= 4096 {
		oldest := lookup.fifo.Front()
		delete(lookup.byHash, oldest.Value.(cachedEnrollProgressRow).key)
		lookup.fifo.Remove(oldest)
	}
	lookup.byHash[hash] = lookup.fifo.PushBack(cachedEnrollProgressRow{key: hash, row: row, validUntil: now + 3000})
	return row, nil
}

func (a *App) DeviceCodes() ext.DeviceCodes {
	if a.installCodes == nil || a.installCodes.store == nil {
		return nil
	}
	return relayDeviceCodes{a.installCodes, a.installCodes.store, a.Machines().Online, a.enrollQuotaNote}
}

func (g *codeGate) Allowed(ip string) bool { return g.limiter.allowed(ip) }

// codeGate is shared by check-in, enrollment and script retrieval; invalid
// codes are counted by the same source address across all three endpoints.
type codeGate struct {
	store        *serverCodeStore
	limiter      invalidCodeLimiter
	sources      keyedLock
	fetchLimiter *ratelimit.Keyed
}

func (g *codeGate) Claim(ctx context.Context, ip, code, kind string, matches func(*sql.Tx, claimedServerCode) (bool, error)) (claimedServerCode, error) {
	unlock, err := g.sources.LockCtx(ctx, ip)
	if err != nil {
		return claimedServerCode{}, err
	}
	defer unlock()
	if !g.limiter.allowed(ip) {
		return claimedServerCode{}, ext.ErrDeviceCodeRateLimited
	}
	result, err := g.store.claimServerCode(ctx, code, kind, matches)
	var failure *serverCodeFailure
	if errors.As(err, &failure) && failure.unknown {
		g.limiter.recordUnknown(ip)
	}
	return result, err
}
func (g *codeGate) Fetch(ctx context.Context, ip, code string) error {
	unlock, err := g.sources.LockCtx(ctx, ip)
	if err != nil {
		return err
	}
	defer unlock()
	if !g.limiter.allowed(ip) {
		return ext.ErrDeviceCodeRateLimited
	}
	if g.fetchLimiter != nil {
		if allowed, _ := g.fetchLimiter.Allow(ip); !allowed {
			return ext.ErrDeviceCodeRateLimited
		}
	}
	err = g.store.fetchInstallCode(ctx, code)
	var failure *serverCodeFailure
	if errors.As(err, &failure) && failure.unknown {
		g.limiter.recordUnknown(ip)
	}
	return err
}
