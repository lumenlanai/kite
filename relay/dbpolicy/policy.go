// Package dbpolicy declares relay table ownership and enforces access at the driver boundary.
package dbpolicy

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/relay/dbpolicy/internal/fixturemarker"
	"github.com/lumenlanai/kite/relay/schedule"
)

type Class string

const (
	Cached   Class = "cached"
	Resident Class = "resident"
	Ledger   Class = "ledger"
	Direct   Class = "direct"
)

type Freshness string

const (
	Immediate Freshness = "immediate"
	Bounded   Freshness = "bounded"
)

type Reason string

const (
	Rare         Reason = "rare"
	Idempotency  Reason = "idempotency"
	Secret       Reason = "secret"
	Journal      Reason = "journal"
	StateMachine Reason = "statemachine"
	Billing      Reason = "billing"
	Migration    Reason = "migration"
	Queue        Reason = "queue"
	Cursor       Reason = "cursor"
	Lease        Reason = "lease"
)

type CrossKind string

const (
	CrossPurge       CrossKind = "purge"
	CrossMerge       CrossKind = "merge"
	CrossMigration   CrossKind = "migration"
	CrossSchemaCheck CrossKind = "schema-check"
	CrossRead        CrossKind = "read"
)

type CrossRef struct {
	File string
	Kind CrossKind
	Note string
}
type Table struct {
	// CachePlugin identifies a projection bound only when that plugin is installed.
	CachePlugin     string `json:",omitempty"`
	Name            string
	Class           Class
	Freshness       Freshness
	MaxStale        time.Duration
	Reason          Reason
	Note            string
	Home            string
	CrossCut        []CrossRef
	RuntimeColumns  []string
	MaxWritesPerMin int
	Retention       string
	Pending         string
}

var registry = struct {
	sync.RWMutex
	tables map[string]Table
}{tables: make(map[string]Table)}

func copyTable(t Table) Table {
	t.CrossCut = append([]CrossRef(nil), t.CrossCut...)
	t.RuntimeColumns = append([]string(nil), t.RuntimeColumns...)
	return t
}
func Register(t Table) {
	if t.Name == "" || t.Name != strings.ToLower(t.Name) || t.Home == "" || t.Retention == "" || t.MaxWritesPerMin < 0 {
		panic("dbpolicy: invalid table " + t.Name)
	}
	switch t.Class {
	case Cached:
		if t.Freshness != Immediate && t.Freshness != Bounded {
			panic("dbpolicy: missing freshness")
		}
		if (t.Freshness == Immediate && t.MaxStale != 0) || (t.Freshness == Bounded && (t.MaxStale <= 0 || t.MaxStale > 30*time.Second)) {
			panic("dbpolicy: invalid freshness bound")
		}
	case Direct:
		switch t.Reason {
		case Rare, Idempotency, Secret, Journal, StateMachine, Billing, Migration, Queue, Cursor, Lease:
		default:
			panic("dbpolicy: invalid direct reason")
		}
	case Resident, Ledger:
	default:
		panic("dbpolicy: invalid class")
	}
	for _, r := range t.CrossCut {
		if r.Kind == CrossRead && t.Class != Direct {
			panic("dbpolicy: cross-read requires Direct table")
		}
		if r.File == "" || r.Note == "" {
			panic("dbpolicy: invalid crosscut")
		}
		switch r.Kind {
		case CrossPurge, CrossMerge, CrossMigration, CrossSchemaCheck, CrossRead:
		default:
			panic("dbpolicy: invalid crosscut kind")
		}
	}
	registry.Lock()
	defer registry.Unlock()
	if _, ok := registry.tables[t.Name]; ok {
		panic("dbpolicy: duplicate " + t.Name)
	}
	registry.tables[t.Name] = copyTable(t)
}
func Lookup(name string) (Table, bool) {
	registry.RLock()
	defer registry.RUnlock()
	t, ok := registry.tables[strings.ToLower(name)]
	if !ok {
		for prefix, v := range registry.tables {
			if strings.HasSuffix(prefix, "*") && strings.HasPrefix(name, strings.TrimSuffix(prefix, "*")) {
				t, ok = v, true
				break
			}
		}
	}
	return copyTable(t), ok
}
func All() []Table {
	registry.RLock()
	defer registry.RUnlock()
	out := make([]Table, 0, len(registry.tables))
	for _, t := range registry.tables {
		out = append(out, copyTable(t))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

type Mode int

const (
	ModeOff Mode = iota
	ModeReport
	ModeStrict
)

var ErrPolicy = errors.New("dbpolicy: violation")

type Observer interface {
	Violation(table, rule string)
	Read(table string, class Class)
	Write(table string, rows int64)
	WriteRateExceeded(table string)
}
type contextKey uint8

const (
	fillKey contextKey = iota
	pathKey
	crossKey
	auditKey
)
const CacheWrite = "write"

type crossPath struct {
	file string
	kind CrossKind
}

func WithCacheFill(ctx context.Context, entity string) context.Context {
	return context.WithValue(context.WithValue(ctx, auditKey, ""), fillKey, entity)
}

// WithCacheAudit marks a sampled source read for cache consistency checking.
// It has exactly the same read-only policy restrictions as a cache fill.
func WithCacheAudit(ctx context.Context, entity string) context.Context {
	return context.WithValue(context.WithValue(ctx, fillKey, ""), auditKey, entity)
}

// CacheAudit returns the table being audited, or empty for ordinary reads/fills.
func CacheAudit(ctx context.Context) string {
	table, _ := ctx.Value(auditKey).(string)
	return table
}
func WithCachePath(ctx context.Context, path string) context.Context {
	return context.WithValue(ctx, pathKey, path)
}
func WithCrossCut(ctx context.Context, file string, kind CrossKind) context.Context {
	return context.WithValue(ctx, crossKey, crossPath{file, kind})
}
func Enforcer(mode Mode, obs Observer) schedule.InstrumentOption {
	var mu sync.Mutex
	type rate struct {
		start time.Time
		n     int
	}
	rates := make(map[string]rate)
	readWindows := make(map[string][]time.Time)
	violation := func(table, rule string, pending, observe bool) error {
		if obs != nil && (observe || mode == ModeStrict && !pending) {
			obs.Violation(table, rule)
		}
		if !observe && mode == ModeStrict && !pending {
			return fmt.Errorf("%w: %s: %s", ErrPolicy, table, rule)
		}
		return nil
	}
	check := func(ctx context.Context, st schedule.Statement, observe bool) error {
		if mode == ModeOff {
			return nil
		}
		plan := planFor(st.Query)
		write := st.Kind == schedule.StmtWrite || plan.write
		migration, _ := ctx.Value(schemaMigrationKey{}).(string)
		fixture, _ := ctx.Value(fixturemarker.Key).(bool)
		fill, _ := ctx.Value(fillKey).(string)
		if fill == "" {
			fill = CacheAudit(ctx)
		}
		if fill != "" && (write || st.Kind == schedule.StmtBegin) {
			return violation(fill, "bypass", false, observe)
		}
		if st.Kind == schedule.StmtBegin || st.Kind == schedule.StmtCommit || st.Kind == schedule.StmtRollback {
			return nil
		}
		tables, err := plan.tables, plan.err
		if err != nil {
			return violation("unknown", "unparsed", false, observe)
		}
		for _, name := range tables {
			if strings.HasPrefix(name, "information_schema.") || (!write && strings.HasPrefix(name, "performance_schema.")) {
				continue
			}
			t, ok := Lookup(name)
			if !ok {
				if historicalStatement(ctx, name, st.Query) {
					continue
				}
				if err := violation(name, "unregistered", false, observe); err != nil {
					return err
				}
				continue
			}
			bareRead := !write && st.Kind == schedule.StmtRead && t.Class == Cached && fill == "" && migration == "" && !fixture
			path, _ := ctx.Value(pathKey).(string)
			bareWrite := write && (plan.writeTargets == nil || plan.writeTargets[name]) && (t.Class == Cached || t.Class == Resident) && path != CacheWrite && migration == "" && !fixture
			if bareRead || bareWrite {
				if err := violation(name, "bypass", t.Pending != "", observe); err != nil {
					return err
				}
			}
			if cross, ok := ctx.Value(crossKey).(crossPath); ok {
				declared := false
				for _, r := range t.CrossCut {
					if r.File == cross.file && r.Kind == cross.kind {
						declared = true
						break
					}
				}
				if !declared {
					if err := violation(name, "crosscut_undeclared", t.Pending != "", observe); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	after := func(ctx context.Context, st schedule.Statement) error {
		if mode == ModeOff || obs == nil {
			return nil
		}
		_ = check(ctx, st, true)
		tables, err := ParseTables(st.Query)
		if err != nil {
			return nil
		}
		for _, name := range tables {
			t, ok := Lookup(name)
			if !ok {
				continue
			}
			if st.Kind == schedule.StmtRead && !mutatingSQL(st.Query) {
				obs.Read(name, t.Class)
				if observer, ok := obs.(interface{ RepeatedRead(string, string) }); ok {
					mu.Lock()
					key := name + "\x00" + st.Source
					now := time.Now()
					recent := readWindows[key]
					kept := recent[:0]
					for _, at := range recent {
						if now.Sub(at) <= 10*time.Second {
							kept = append(kept, at)
						}
					}
					repeat := len(kept) >= 4
					kept = append(kept, now)
					if len(kept) > 4 {
						kept = kept[len(kept)-4:]
					}
					readWindows[key] = kept
					mu.Unlock()
					if repeat {
						observer.RepeatedRead(name, st.Source)
					}
				}
			} else if (st.Kind == schedule.StmtWrite || mutatingSQL(st.Query)) && st.Err == nil {
				obs.Write(name, st.Rows)
				if t.MaxWritesPerMin > 0 {
					mu.Lock()
					r := rates[name]
					now := time.Now()
					if now.Sub(r.start) >= time.Minute {
						r = rate{start: now}
					}
					r.n++
					rates[name] = r
					mu.Unlock()
					if r.n > t.MaxWritesPerMin {
						obs.WriteRateExceeded(name)
					}
				}
			}
		}
		return nil
	}
	return schedule.WithStatementHook(func(ctx context.Context, st schedule.Statement) error { return check(ctx, st, false) }, after)
}
