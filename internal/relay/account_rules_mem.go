package relay

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"time"

	"github.com/lumenlanai/kite/relay/cache"
)

// memRuleRepo 是内存实现（单测 / dev / 无 DSN）。变更函数与 MySQL 实现同一份（ruleSnapshot），
// 这里只负责「按账号串行化、整体替换」。
type memRuleRepo struct {
	ca2RuleBinding
	mu     sync.Mutex
	owners map[string]*memRuleOwner
}

type memRuleOwner struct {
	revision uint64
	nextSeq  int
	rules    map[string]AccountRule
	events   []ruleEvent
	idem     map[string]memRuleIdem
}

type memRuleIdem struct {
	op, argsSHA string
	result      json.RawMessage
	at          time.Time
}

func newMemRuleRepo() *memRuleRepo {
	r := &memRuleRepo{owners: map[string]*memRuleOwner{}}
	r.bindRulesCA2(cache.NewRegistry(nil, nil))
	return r
}

var _ ruleRepo = (*memRuleRepo)(nil)

func (r *memRuleRepo) ownerLocked(owner string) *memRuleOwner {
	o := r.owners[owner]
	if o == nil {
		o = &memRuleOwner{nextSeq: 1, rules: map[string]AccountRule{}, idem: map[string]memRuleIdem{}}
		r.owners[owner] = o
	}
	return o
}

func (o *memRuleOwner) snapshot(owner string) *ruleSnapshot {
	snap := newRuleSnapshot(owner)
	snap.Revision, snap.NextSeq = o.revision, o.nextSeq
	for _, rule := range o.rules {
		snap.Rules = append(snap.Rules, cloneRule(rule))
	}
	sort.Slice(snap.Rules, func(i, j int) bool { return snap.Rules[i].Seq < snap.Rules[j].Seq })
	for _, e := range o.events {
		if e.Kind == ruleEventConflictAck {
			var ack ruleAck
			if json.Unmarshal(e.Detail, &ack) == nil {
				snap.acks[e.RuleID] = append(snap.acks[e.RuleID], ack)
			}
		}
	}
	return snap
}

func cloneRule(r AccountRule) AccountRule {
	r.Scenes = append([]string(nil), r.Scenes...)
	r.Sources = append([]ruleSource(nil), r.Sources...)
	r.DerivedFrom = append([]string(nil), r.DerivedFrom...)
	if r.Gate != nil {
		g := *r.Gate
		r.Gate = &g
	}
	return r
}

func (r *memRuleRepo) Tx(ctx context.Context, owner string, idem *ruleIdem, fn func(*ruleSnapshot) (any, error)) (json.RawMessage, bool, error) {
	return r.ruleTxCA2(ctx, owner, idem, fn)
}

func (r *memRuleRepo) Replay(_ context.Context, owner string, idem *ruleIdem) (json.RawMessage, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	prev, ok := r.ownerLocked(owner).idem[idem.Key]
	if !ok || prev.at.Before(time.Now().UTC().Add(-ruleIdemRetention)) {
		return nil, false, nil
	}
	if prev.op != idem.Op || prev.argsSHA != idem.ArgsSHA {
		return nil, false, &ruleError{code: ruleCodeIdemReused}
	}
	return prev.result, true, nil
}

func (r *memRuleRepo) Snapshot(ctx context.Context, owner string) (*ruleSnapshot, error) {
	return r.snapshotRulesCA2(ctx, owner)
}

func (r *memRuleRepo) Events(_ context.Context, owner, kind string) ([]ruleEvent, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []ruleEvent{}
	for _, e := range r.ownerLocked(owner).events {
		if kind == "" || e.Kind == kind {
			out = append(out, e)
		}
	}
	return out, nil
}

func (r *memRuleRepo) AppendEvents(_ context.Context, owner string, events []ruleEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	o := r.ownerLocked(owner)
	seen := map[string]bool{}
	for _, e := range o.events {
		if e.Dedupe != "" {
			seen[e.Dedupe] = true
		}
	}
	for _, e := range events {
		if e.Dedupe != "" && seen[e.Dedupe] {
			continue
		}
		o.events = append(o.events, e)
		if e.Dedupe != "" {
			seen[e.Dedupe] = true
		}
	}
	return nil
}

// DeleteOwner 注销账号时清掉这个账号的守则（有库时由 accountDeletionTables 统一清）。
func (r *memRuleRepo) DeleteOwner(owner string) { r.deleteRuleOwnerCA2(owner) }
