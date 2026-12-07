package relay

import (
	"cmp"
	"slices"
	"time"
)

const actionRefTombstonesMax = 1024

type actionRefTombstone struct {
	Owner, Kind, Ref string
	Rev              uint64
	DeletedAt        time.Time
}

func (s *memActionDossierStore) clearRefTombstone(id, kind, ref string) {
	s.refTombstones[id] = slices.DeleteFunc(s.refTombstones[id], func(r actionRefTombstone) bool { return r.Kind == kind && r.Ref == ref })
}

// Expired deletion history cannot be used to silently recreate an old ref:
// retain a durable read-cursor floor alongside the bounded tombstone history.
func (s *memActionDossierStore) pruneRefTombstones(id string, floor uint64) uint64 {
	rows := s.refTombstones[id]
	if len(rows) <= actionRefTombstonesMax {
		return floor
	}
	slices.SortFunc(rows, func(a, b actionRefTombstone) int {
		if c := cmp.Compare(a.Rev, b.Rev); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		return cmp.Compare(a.Ref, b.Ref)
	})
	removed := len(rows) - actionRefTombstonesMax
	for _, r := range rows[:removed] {
		floor = max(floor, r.Rev)
	}
	s.refTombstones[id] = slices.Clone(rows[removed:])
	return floor
}
