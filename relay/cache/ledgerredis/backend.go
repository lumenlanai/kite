package ledgerredis

import (
	"context"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/lumenlanai/kite/relay/cache"
)

const Prefix = "kite:usage:{ku}:"

//go:embed usage_apply.lua
var applySource string

//go:embed usage_mark.lua
var markSource string

var applyScript = redis.NewScript(applySource)
var markScript = redis.NewScript(markSource)

type Config struct {
	Addr, Username, Password          string
	DB                                int
	Prefix                            string
	KeyTTL, WriteTimeout, ReadTimeout time.Duration
	BreakerFailures                   int
	ProbeEvery                        time.Duration
}

type Backend struct {
	cfg       Config
	client    redis.UniversalClient
	breaker   *circuitBreaker
	probeMu   sync.Mutex
	lastProbe time.Time
}

var _ cache.LedgerBackend = (*Backend)(nil)

func New(cfg Config, client redis.UniversalClient) (*Backend, error) {
	if cfg.Prefix == "" {
		cfg.Prefix = Prefix
	}
	if cfg.Prefix != Prefix || cfg.DB < 0 {
		return nil, errors.New("ledgerredis: invalid namespace")
	}
	if cfg.KeyTTL == 0 {
		cfg.KeyTTL = 7 * 24 * time.Hour
	}
	if cfg.WriteTimeout == 0 {
		cfg.WriteTimeout = 100 * time.Millisecond
	}
	if cfg.ReadTimeout == 0 {
		cfg.ReadTimeout = 50 * time.Millisecond
	}
	if cfg.BreakerFailures == 0 {
		cfg.BreakerFailures = 3
	}
	if cfg.ProbeEvery == 0 {
		cfg.ProbeEvery = 5 * time.Second
	}
	if cfg.KeyTTL < time.Second || cfg.WriteTimeout <= 0 || cfg.ReadTimeout <= 0 {
		return nil, errors.New("ledgerredis: invalid timeouts")
	}
	breaker, err := newCircuitBreaker(cfg.BreakerFailures, cfg.ProbeEvery)
	if err != nil {
		return nil, err
	}
	if client == nil {
		if strings.TrimSpace(cfg.Addr) == "" {
			return nil, errors.New("ledgerredis: missing address")
		}
		client = redis.NewClient(&redis.Options{Addr: cfg.Addr, Username: cfg.Username, Password: cfg.Password, DB: cfg.DB, MaxRetries: -1, DialTimeout: cfg.WriteTimeout, ReadTimeout: cfg.ReadTimeout, WriteTimeout: cfg.WriteTimeout, PoolTimeout: cfg.WriteTimeout, ContextTimeoutEnabled: true})
	}
	b := &Backend{cfg: cfg, client: client, breaker: breaker}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.WriteTimeout)
	defer cancel()
	if err := applyScript.Load(ctx, client).Err(); err != nil {
		b.breaker.trip(time.Now())
		return b, nil
	}
	if err := markScript.Load(ctx, client).Err(); err != nil {
		b.breaker.trip(time.Now())
	}
	return b, nil
}

func encode(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
func (b *Backend) session(k cache.LedgerKey) string {
	return b.cfg.Prefix + "s:" + encode(k.Owner) + ":" + encode(k.Scope) + ":" + encode(k.ID)
}
func (b *Backend) owner(owner string) string { return b.cfg.Prefix + "o:" + encode(owner) }
func (b *Backend) dirty() string             { return b.cfg.Prefix + "dirty" }
func (b *Backend) parse(key string) (cache.LedgerKey, error) {
	prefix := b.cfg.Prefix + "s:"
	if !strings.HasPrefix(key, prefix) {
		return cache.LedgerKey{}, errors.New("ledgerredis: foreign key")
	}
	parts := strings.Split(strings.TrimPrefix(key, prefix), ":")
	if len(parts) != 3 {
		return cache.LedgerKey{}, errors.New("ledgerredis: invalid key")
	}
	values := make([]string, 3)
	for i, s := range parts {
		raw, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			return cache.LedgerKey{}, err
		}
		values[i] = string(raw)
	}
	return cache.LedgerKey{Owner: values[0], Scope: values[1], ID: values[2]}, nil
}
func (b *Backend) Healthy() bool { return b.breaker.status() == breakerClosed }
func (b *Backend) Probe(ctx context.Context) (bool, error) {
	now := time.Now()
	b.probeMu.Lock()
	// Open circuits use the breaker's own next-probe deadline. Applying the
	// healthy PING throttle as well could postpone an eligible probe to 10s.
	if b.breaker.status() == breakerClosed && now.Sub(b.lastProbe) < b.cfg.ProbeEvery {
		b.probeMu.Unlock()
		return false, nil
	}
	ticket, ok := b.breaker.allow(now)
	if !ok {
		b.probeMu.Unlock()
		return false, nil
	}
	b.lastProbe = now
	b.probeMu.Unlock()
	work, cancel := context.WithTimeout(ctx, b.cfg.ReadTimeout)
	defer cancel()
	err := b.client.Ping(work).Err()
	b.breaker.finish(ticket, time.Now(), err)
	return ticket.probe && err == nil, err
}
func (b *Backend) operation(ctx context.Context, read bool, fn func(context.Context) error) error {
	ticket, ok := b.breaker.normal()
	if !ok {
		return errOpen
	}
	// Half-open probes belong to Probe, not arbitrary writes/reads.
	if ticket.probe {
		b.breaker.finish(ticket, time.Now(), errOpen)
		return errOpen
	}
	timeout := b.cfg.WriteTimeout
	if read {
		timeout = b.cfg.ReadTimeout
	}
	work, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := fn(work)
	b.breaker.finish(ticket, time.Now(), err)
	return err
}

var errOpen = errors.New("ledgerredis: circuit open")

// Usage IDs encode task (64 bytes) and native session (191 bytes). Keep the
// Redis wire encoding intact while admitting this bounded composite identity.
func validKey(k cache.LedgerKey) bool {
	return k.Owner != "" && k.Scope != "" && k.ID != "" && len(k.Owner) <= 191 && len(k.Scope) <= 191 && len(k.ID) <= 512
}
func (b *Backend) Apply(ctx context.Context, d cache.Delta) (cache.ApplyResult, error) {
	if !validKey(d.Key) || d.Epoch == "" || len(d.Epoch) > 191 || d.Rev == 0 || len(d.Add)+len(d.Set) > 128 {
		return cache.NeedResync, errors.New("ledgerredis: invalid delta")
	}
	// Only an explicitly absolute report is a complete start after eviction.
	// Ordinary deltas can carry metadata Set fields without cumulative counters.
	args := []any{d.Epoch, strconv.FormatUint(d.Rev, 10), strconv.FormatUint(d.PrevRev, 10), flag(d.Absolute), flag(d.Absolute), time.Now().UnixMilli(), int64(b.cfg.KeyTTL / time.Second), len(d.Add)}
	appendFields := func(fields map[string]int64, add bool) error {
		keys := make([]string, 0, len(fields))
		for name, v := range fields {
			if name == "" || len(name) > 2048 || strings.ContainsAny(name, "\x00\r\n") || add && v < 0 {
				return errors.New("ledgerredis: invalid field")
			}
			if add {
				if _, ok := d.Set[name]; ok {
					return errors.New("ledgerredis: overlapping field")
				}
			}
			keys = append(keys, name)
		}
		sort.Strings(keys)
		for _, name := range keys {
			args = append(args, name, strconv.FormatInt(fields[name], 10))
		}
		return nil
	}
	if err := appendFields(d.Add, true); err != nil {
		return cache.NeedResync, err
	}
	args = append(args, len(d.Set))
	if err := appendFields(d.Set, false); err != nil {
		return cache.NeedResync, err
	}
	var code int64
	err := b.operation(ctx, false, func(work context.Context) error {
		var err error
		code, err = applyScript.Run(work, b.client, []string{b.session(d.Key), b.dirty(), b.owner(d.Key.Owner)}, args...).Int64()
		return err
	})
	if err != nil {
		if errors.Is(err, errOpen) {
			return cache.Degraded, nil
		}
		return cache.Degraded, err
	}
	switch code {
	case 1:
		return cache.Applied, nil
	case 0:
		return cache.Duplicate, nil
	case -1:
		return cache.NeedResync, nil
	default:
		return cache.Degraded, fmt.Errorf("ledgerredis: unexpected apply result %d", code)
	}
}
func flag(v bool) string {
	if v {
		return "1"
	}
	return "0"
}
func (b *Backend) Read(ctx context.Context, k cache.LedgerKey) (cache.Snapshot, bool, error) {
	var data map[string]string
	err := b.operation(ctx, true, func(work context.Context) error {
		var err error
		data, err = b.client.HGetAll(work, b.session(k)).Result()
		return err
	})
	if err != nil {
		return cache.Snapshot{}, false, err
	}
	if len(data) == 0 {
		return cache.Snapshot{}, false, nil
	}
	rev, err := strconv.ParseUint(data["rev"], 10, 64)
	if err != nil {
		return cache.Snapshot{}, false, err
	}
	sr, err := strconv.ParseUint(data["sr"], 10, 64)
	if err != nil {
		return cache.Snapshot{}, false, err
	}
	ts, err := strconv.ParseInt(data["ts"], 10, 64)
	if err != nil {
		return cache.Snapshot{}, false, err
	}
	s := cache.Snapshot{Key: k, Epoch: data["ep"], Rev: rev, SettledRev: sr, Final: data["fin"] == "1", UpdatedAt: time.UnixMilli(ts).UTC(), Fields: make(map[string]int64)}
	for name, value := range data {
		if strings.HasPrefix(name, "f:") {
			v, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return cache.Snapshot{}, false, err
			}
			s.Fields[strings.TrimPrefix(name, "f:")] = v
		}
	}
	return s, true, nil
}
func (b *Backend) DirtyBefore(ctx context.Context, before time.Time, limit int) ([]cache.LedgerKey, error) {
	if !b.Healthy() {
		return nil, nil
	}
	if limit <= 0 {
		return nil, nil
	}
	keys := make([]cache.LedgerKey, 0, limit)
	for {
		var members []string
		err := b.operation(ctx, true, func(work context.Context) error {
			var err error
			members, err = b.client.ZRangeByScore(work, b.dirty(), &redis.ZRangeBy{Min: "-inf", Max: strconv.FormatInt(before.UnixMilli(), 10), Offset: int64(len(keys)), Count: int64(max(limit, 64))}).Result()
			return err
		})
		if err != nil {
			return nil, err
		}

		for _, member := range members {
			k, err := b.parse(member)
			if err != nil {
				return nil, err
			}
			var exists int64
			err = b.operation(ctx, true, func(work context.Context) error {
				var e error
				exists, e = b.client.Exists(work, member).Result()
				return e
			})
			if err != nil {
				return nil, err
			}
			if exists == 0 {
				// Expired/evicted hash has no snapshot to checkpoint. Removing its
				// stale index entry is safe; daemon absolute resync recreates it.
				if err = b.operation(ctx, false, func(work context.Context) error {
					return b.client.Watch(work, func(tx *redis.Tx) error {
						exists, err := tx.Exists(work, member).Result()
						if err != nil || exists != 0 {
							return err
						}
						_, err = tx.TxPipelined(work, func(pipe redis.Pipeliner) error { pipe.ZRem(work, b.dirty(), member); return nil })
						if errors.Is(err, redis.TxFailedErr) {
							return nil
						}
						return err
					}, member)
				}); err != nil {
					return nil, err
				}
				continue
			}
			keys = append(keys, k)
			if len(keys) >= limit {
				return keys, nil
			}
		}
		if len(members) < max(limit, 64) {
			return keys, nil
		}
		// A whole batch may have been evicted. Continue after removing those
		// stale members instead of reporting idle while later live keys wait.
	}
}
func (b *Backend) mark(ctx context.Context, k cache.LedgerKey, epoch string, rev uint64, final bool) error {
	return b.operation(ctx, false, func(work context.Context) error {
		return markScript.Run(work, b.client, []string{b.session(k), b.dirty()}, epoch, strconv.FormatUint(rev, 10), flag(final), int64(time.Hour/time.Second)).Err()
	})
}
func (b *Backend) MarkFlushed(ctx context.Context, k cache.LedgerKey, epoch string, rev uint64) error {
	return b.mark(ctx, k, epoch, rev, false)
}
func (b *Backend) MarkFinal(ctx context.Context, k cache.LedgerKey, epoch string, rev uint64) error {
	return b.mark(ctx, k, epoch, rev, true)
}
func (b *Backend) PurgeOwner(ctx context.Context, owner string) error {
	return b.operation(ctx, false, func(work context.Context) error {
		members, err := b.client.SMembers(work, b.owner(owner)).Result()
		if err != nil {
			return err
		}
		// The owner index can expire while non-expiring dirty members remain.
		// ZSCAN, never KEYS/FLUSH, cleans those exact owner identities as well.
		var cursor uint64
		for {
			extra, next, err := b.client.ZScan(work, b.dirty(), cursor, b.cfg.Prefix+"s:"+encode(owner)+":*", 256).Result()
			if err != nil {
				return err
			}
			for i := 0; i < len(extra); i += 2 {
				members = append(members, extra[i])
			}
			cursor = next
			if cursor == 0 {
				break
			}
		}
		pipe := b.client.TxPipeline()
		for _, member := range members {
			k, err := b.parse(member)
			if err != nil || k.Owner != owner {
				return errors.New("ledgerredis: owner index conflict")
			}
			pipe.Del(work, member)
			pipe.ZRem(work, b.dirty(), member)
		}
		pipe.Del(work, b.owner(owner))
		_, err = pipe.Exec(work)
		return err
	})
}

func (b *Backend) OldestDirtyAge(ctx context.Context) (time.Duration, error) {
	var entries []redis.Z
	err := b.operation(ctx, true, func(work context.Context) error {
		var err error
		entries, err = b.client.ZRangeWithScores(work, b.dirty(), 0, 0).Result()
		return err
	})
	if err != nil || len(entries) == 0 {
		return 0, err
	}
	return max(time.Duration(0), time.Since(time.UnixMilli(int64(entries[0].Score)))), nil
}
