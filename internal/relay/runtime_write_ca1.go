package relay

import (
	"context"
	"database/sql"
	"sort"
	"strings"
	"time"
)

// Flush timestamps in bounded statements: Runtime's per-round write budget is
// 60 statements, rather than one statement for every dirty connection.
func flushTimestampsCA1(ctx context.Context, db *sql.DB, prefix, idColumn, valueColumn string, values map[ca1OwnerID]int64) error {
	if db == nil || len(values) == 0 {
		return nil
	}
	keys := make([]ca1OwnerID, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Owner != keys[j].Owner {
			return keys[i].Owner < keys[j].Owner
		}
		return keys[i].ID < keys[j].ID
	})
	const batchSize = 2048
	for first := 0; first < len(keys); first += batchSize {
		batch := keys[first:min(first+batchSize, len(keys))]
		var query strings.Builder
		query.WriteString(prefix)
		args := make([]any, 0, 5*len(batch))
		for _, k := range batch {
			query.WriteString(" WHEN " + idColumn + "=? AND owner=? THEN ?")
			args = append(args, k.ID, k.Owner, values[k])
		}
		query.WriteString(" ELSE " + valueColumn + " END WHERE ")
		for i, k := range batch {
			if i > 0 {
				query.WriteString(" OR ")
			}
			query.WriteString("(" + idColumn + "=? AND owner=?)")
			args = append(args, k.ID, k.Owner)
		}
		if _, err := db.ExecContext(ctx, query.String(), args...); err != nil {
			return err
		}
	}
	return nil
}
func (s *agentAuthStore) flushUsedCA1(ctx context.Context, batch map[ca1OwnerID]time.Time) error {
	values := make(map[ca1OwnerID]int64, len(batch))
	for k, v := range batch {
		values[k] = v.UnixMilli()
	}
	return flushTimestampsCA1(ctx, s.db, "UPDATE agent_credentials SET last_used_at=CASE", "id", "last_used_at", values)
}
