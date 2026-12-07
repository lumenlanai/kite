package sqlx

import (
	"database/sql"
	"time"
)

// TimeOrNull 把 *time.Time 转可写入的 interface（nil → SQL NULL）。
func TimeOrNull(t *time.Time) interface{} {
	if t == nil {
		return nil
	}
	return *t
}

// MySQL DATETIME(6) stores microseconds. Canonicalize timestamps before returning
// newly inserted objects so an immediate optimistic update compares the same value
// that a SELECT reads back from MySQL.
func CanonicalTime(value time.Time) time.Time {
	return value.UTC().Truncate(time.Microsecond)
}

func NullTimePtr(n sql.NullTime) *time.Time {
	if !n.Valid {
		return nil
	}
	t := n.Time
	return &t
}
