package relay

import (
	"database/sql"

	"github.com/lumenlanai/kite/ext"
)

func rollbackServerTx(tx *sql.Tx) { ext.RollbackServerTx(tx) }
