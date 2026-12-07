package relay

import (
	"context"
	"database/sql"
)

type legacyPurposeCA1 struct{ machine, kind, owner string }

func legacyMachinePurposesCA1(ctx context.Context, tx *sql.Tx) ([]legacyPurposeCA1, error) {
	// The synchronous migration caller already supplies WithSchemaMigration.
	// Registries cannot be constructed until that migration has completed.
	rows, err := tx.QueryContext(ctx, `SELECT m.id, m.machine_kind,
		COALESCE((SELECT t.owner FROM machine_tokens t WHERE t.machine_id=m.id ORDER BY t.issued_at DESC LIMIT 1), '')
		FROM machines m WHERE m.machine_kind <> ''`)
	if err != nil {
		return nil, err
	}
	var legacies []legacyPurposeCA1
	for rows.Next() {
		var l legacyPurposeCA1
		if err := rows.Scan(&l.machine, &l.kind, &l.owner); err != nil {
			_ = rows.Close()
			return nil, err
		}
		legacies = append(legacies, l)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	return legacies, nil
}
