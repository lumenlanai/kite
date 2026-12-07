package dbpolicy

import (
	"sort"
	"sync"
)

type sqlPlan struct {
	tables       []string
	writeTargets map[string]bool // nil: uncertain, so all referenced tables remain targets
	write        bool
	err          error
}

// SQL metadata is immutable and bounded by both entry count and query bytes.
// No row values enter this cache. A driver fallback reuses the same parse plan.
var plans = struct {
	sync.RWMutex
	items map[string]sqlPlan
	bytes int
}{items: make(map[string]sqlPlan)}

func planFor(query string) sqlPlan {
	plans.RLock()
	plan, ok := plans.items[query]
	plans.RUnlock()
	if ok {
		return plan
	}
	tokens, err := sqlTokens(query)
	plan = sqlPlan{err: err}
	if err == nil {
		plan.tables, plan.err = parseTableTokens(tokens)
		plan.write = mutatingTokens(tokens)
		if plan.write && plan.err == nil {
			quoted, quoteErr := tokenizeSQL(query, true)
			if targets, ok := parseWriteTargets(quoted); quoteErr == nil && ok {
				plan.writeTargets = make(map[string]bool, len(targets))
				all := make(map[string]bool, len(plan.tables)+len(targets))
				for _, name := range plan.tables {
					all[name] = true
				}
				for _, name := range targets {
					plan.writeTargets[name] = true
					all[name] = true
				}
				plan.tables = make([]string, 0, len(all))
				for name := range all {
					plan.tables = append(plan.tables, name)
				}
				sort.Strings(plan.tables)
			}
		}
	}
	if len(query) > 64<<10 {
		return plan
	}
	plans.Lock()
	defer plans.Unlock()
	if prior, ok := plans.items[query]; ok {
		return prior
	}
	if len(plans.items) >= 4096 || plans.bytes+len(query) > 8<<20 {
		plans.items = make(map[string]sqlPlan)
		plans.bytes = 0
	}
	plans.items[query] = plan
	plans.bytes += len(query)
	return plan
}

// ParseTables returns a caller-owned table list; callers cannot mutate the
// immutable plan subsequently used for policy enforcement.
func ParseTables(query string) ([]string, error) {
	plan := planFor(query)
	return append([]string(nil), plan.tables...), plan.err
}
func mutatingSQL(query string) bool { return planFor(query).write }
