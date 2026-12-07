package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

type machineScopeRow struct {
	id      string
	payload []byte
}

// scopeRewrite is one machine-list transformation applied to every stored scope.
type scopeRewrite struct {
	credential, grant, device func(json.RawMessage) (json.RawMessage, bool, error)
}

// removeMachineScopesTx changes only this owner's rows and runs in the same
// transaction as the machine removal. The caller owns commit and cache refresh.
func removeMachineScopesTx(ctx context.Context, tx *sql.Tx, owner, machineID string) error {
	return rewriteMachineScopesTx(ctx, tx, owner, scopeRewrite{
		credential: func(raw json.RawMessage) (json.RawMessage, bool, error) {
			return removeMachineCredentialScope(raw, machineID)
		},
		grant: func(raw json.RawMessage) (json.RawMessage, bool, error) {
			return removeMachineGrantList(raw, machineID)
		},
		device: func(raw json.RawMessage) (json.RawMessage, bool, error) {
			return removeMachineDeviceScope(raw, machineID)
		},
	})
}

// replaceMachineScopesTx moves every stored scope entry for from onto to (merge).
func replaceMachineScopesTx(ctx context.Context, tx *sql.Tx, owner, from, to string) error {
	return rewriteMachineScopesTx(ctx, tx, owner, scopeRewrite{
		credential: func(raw json.RawMessage) (json.RawMessage, bool, error) {
			return replaceMachineCredentialScope(raw, from, to)
		},
		grant: func(raw json.RawMessage) (json.RawMessage, bool, error) {
			return replaceMachineGrantList(raw, from, to)
		},
		device: func(raw json.RawMessage) (json.RawMessage, bool, error) {
			return replaceMachineDeviceScope(raw, from, to)
		},
	})
}

func rewriteMachineScopesTx(ctx context.Context, tx *sql.Tx, owner string, rw scopeRewrite) error {
	if err := rewriteCredentialScopesCA1(ctx, tx, owner, rw); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT task_id,machines_json FROM agent_task_dispatch_grants WHERE owner=? ORDER BY task_id FOR UPDATE", owner)
	if err != nil {
		return err
	}
	var grants []machineScopeRow
	for rows.Next() {
		var row machineScopeRow
		if err = rows.Scan(&row.id, &row.payload); err != nil {
			_ = rows.Close()
			return err
		}
		grants = append(grants, row)
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	for _, row := range grants {
		payload, changed, e := rw.grant(json.RawMessage(row.payload))
		if e != nil {
			return fmt.Errorf("dispatch grant scope: %w", e)
		}
		if changed {
			if _, e = tx.ExecContext(ctx, "UPDATE agent_task_dispatch_grants SET machines_json=? WHERE task_id=? AND owner=?", []byte(payload), row.id, owner); e != nil {
				return e
			}
		}
	}
	rows, err = tx.QueryContext(ctx, "SELECT device_hash,payload FROM agent_auth_devices WHERE JSON_UNQUOTE(JSON_EXTRACT(payload, '$.owner'))=? ORDER BY device_hash FOR UPDATE", owner)
	if err != nil {
		return err
	}
	var devices []machineScopeRow
	for rows.Next() {
		var row machineScopeRow
		if err = rows.Scan(&row.id, &row.payload); err != nil {
			_ = rows.Close()
			return err
		}
		devices = append(devices, row)
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	for _, row := range devices {
		payload, changed, e := rw.device(json.RawMessage(row.payload))
		if e != nil {
			return fmt.Errorf("device authorization scope: %w", e)
		}
		if changed {
			if _, e = tx.ExecContext(ctx, "UPDATE agent_auth_devices SET payload=? WHERE device_hash=?", []byte(payload), row.id); e != nil {
				return e
			}
		}
	}
	return nil
}
