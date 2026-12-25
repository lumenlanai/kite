package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/lumenlanai/kite/internal/relay/flows"
	"github.com/lumenlanai/kite/wire"
)

// Flows and their versions live in MySQL only, like the connections they call:
// the routes are refused without it. Runs are written elsewhere; this file only
// reads them.

const flowColumns = "id,owner,app,product_id,product_name,kind,name,version,created_at_ms,updated_at_ms"

type flowRow struct {
	ID, Owner, App, ProductID, ProductName, Kind, Name string
	Version                                            int
	CreatedMS, UpdatedMS                               int64
}

func (f flowRow) view() wire.Flow {
	return wire.Flow{FlowID: f.ID, App: f.App, Product: wire.FlowProduct{ID: f.ProductID, Name: f.ProductName},
		Kind: f.Kind, Name: f.Name, Version: f.Version, UpdatedAt: flowTime(f.UpdatedMS)}
}

func scanFlow(row interface{ Scan(...any) error }) (flowRow, error) {
	var f flowRow
	err := row.Scan(&f.ID, &f.Owner, &f.App, &f.ProductID, &f.ProductName, &f.Kind, &f.Name, &f.Version, &f.CreatedMS, &f.UpdatedMS)
	return f, err
}

func flowTime(ms int64) string {
	if ms == 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

type flowStore struct{ db *sql.DB }

func (a *App) flowStore() flowStore { return flowStore{db: a.mcp.store.db} }

func flowRefusal(code string) *flows.Error {
	return &flows.Error{FlowErrorResponse: wire.FlowErrorResponse{Code: code}}
}

func flowConflict(version int) error {
	refused := flowRefusal(wire.FlowErrVersionConflict)
	refused.Version = &version
	return refused
}

// flow answers flow_not_found for someone else's flow too.
func (s flowStore) flow(ctx context.Context, owner, id string) (flowRow, error) {
	f, err := scanFlow(s.db.QueryRowContext(ctx, "SELECT "+flowColumns+" FROM app_flows WHERE id=? AND owner=?", id, owner))
	if errors.Is(err, sql.ErrNoRows) {
		return f, flowRefusal(wire.FlowErrNotFound)
	}
	return f, err
}

// list returns the flows changed most recently first. after is the last row of
// the page before.
func (s flowStore) list(ctx context.Context, owner, app, after string, limit int) ([]flowRow, string, error) {
	query, args := "SELECT "+flowColumns+" FROM app_flows WHERE owner=?", []any{owner}
	if app != "" {
		query, args = query+" AND app=?", append(args, app)
	}
	if stamp, id, ok := strings.Cut(after, ":"); ok {
		ms, err := strconv.ParseInt(stamp, 10, 64)
		if err != nil {
			return nil, "", flowRefusal(wire.FlowErrInvalid)
		}
		query, args = query+" AND (updated_at_ms<? OR updated_at_ms=? AND id<?)", append(args, ms, ms, id)
	}
	rows, err := s.db.QueryContext(ctx, query+" ORDER BY updated_at_ms DESC,id DESC LIMIT ?", append(args, limit+1)...)
	out, err := mcpRows(rows, err, scanFlow)
	if err != nil || len(out) <= limit {
		return out, "", err
	}
	last := out[limit-1]
	return out[:limit], strconv.FormatInt(last.UpdatedMS, 10) + ":" + last.ID, nil
}

type flowVersionRow struct {
	wire.FlowVersion
	Scripts map[string]string
}

func (s flowStore) version(ctx context.Context, flowID string, version int, withScripts bool) (flowVersionRow, error) {
	out := flowVersionRow{FlowVersion: wire.FlowVersion{FlowID: flowID, Version: version}}
	var definition, author []byte
	var scripts sql.NullString
	var created int64
	err := s.db.QueryRowContext(ctx, "SELECT digest,definition,IF(?,scripts,NULL),note,author,created_at_ms FROM app_flow_versions WHERE flow_id=? AND version=?",
		withScripts, flowID, version).Scan(&out.Digest, &definition, &scripts, &out.Note, &author, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return out, flowRefusal(wire.FlowErrNotFound)
	}
	if err != nil {
		return out, err
	}
	out.CreatedAt = flowTime(created)
	if scripts.Valid {
		if err := json.Unmarshal([]byte(scripts.String), &out.Scripts); err != nil {
			return out, err
		}
	}
	return out, errors.Join(json.Unmarshal(definition, &out.Definition), json.Unmarshal(author, &out.Author))
}

// save adds a version to a flow, or creates the flow when base is zero. A
// version is never changed once written.
func (s flowStore) save(ctx context.Context, f flowRow, base int, v flowVersionRow) error {
	definition, err := json.Marshal(v.Definition)
	if err != nil {
		return err
	}
	author, err := json.Marshal(v.Author)
	if err != nil {
		return err
	}
	var scripts any
	if len(v.Scripts) > 0 {
		raw, err := json.Marshal(v.Scripts)
		if err != nil {
			return err
		}
		scripts = string(raw)
	}
	err = mcpStore{db: s.db}.transaction(ctx, func(tx *sql.Tx) error {
		if base == 0 {
			if _, err := tx.ExecContext(ctx, "INSERT INTO app_flows ("+flowColumns+") VALUES ("+mcpSQLSlots(10)+")",
				f.ID, f.Owner, f.App, f.ProductID, f.ProductName, f.Kind, f.Name, v.Version, f.CreatedMS, f.UpdatedMS); err != nil {
				return err
			}
		} else {
			result, err := tx.ExecContext(ctx, "UPDATE app_flows SET name=?,product_name=?,version=?,updated_at_ms=? WHERE id=? AND owner=? AND version=?",
				f.Name, f.ProductName, v.Version, f.UpdatedMS, f.ID, f.Owner, base)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n == 0 {
				return errors.Join(err, flowConflict(base+1))
			}
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO app_flow_versions (flow_id,version,digest,definition,scripts,note,author,created_at_ms) VALUES ("+mcpSQLSlots(8)+")",
			f.ID, v.Version, v.Digest, string(definition), scripts, v.Note, string(author), f.UpdatedMS)
		return err
	})
	if mcpDuplicate(err) {
		// Another flow already has this name for the product and purpose.
		var version int
		if read := s.db.QueryRowContext(ctx, "SELECT version FROM app_flows WHERE owner=? AND app=? AND product_id=? AND kind=? AND name=?",
			f.Owner, f.App, f.ProductID, f.Kind, f.Name).Scan(&version); read != nil {
			return errors.Join(err, read)
		}
		return flowConflict(version)
	}
	return err
}

const flowRunColumns = "r.id,r.flow_id,f.app,f.product_id,f.product_name,r.kind,r.version_label,r.state,r.code,r.rev,r.started_at_ms,r.finished_at_ms"

func scanFlowRunSummary(row interface{ Scan(...any) error }) (wire.FlowRunSummary, error) {
	var r wire.FlowRunSummary
	var started, finished sql.NullInt64
	err := row.Scan(&r.RunID, &r.FlowID, &r.App, &r.Product.ID, &r.Product.Name, &r.Kind, &r.VersionLabel, &r.State, &r.Code, &r.Rev, &started, &finished)
	r.StartedAt, r.FinishedAt = flowTime(started.Int64), flowTime(finished.Int64)
	return r, err
}

// lastRuns returns the newest run of each flow that has one.
func (s flowStore) lastRuns(ctx context.Context, owner string, ids []any) (map[string]*wire.FlowRunSummary, error) {
	out := map[string]*wire.FlowRunSummary{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+flowRunColumns+" FROM app_flow_runs r JOIN app_flows f ON f.id=r.flow_id WHERE r.owner=? AND r.id IN ("+
		"SELECT SUBSTRING_INDEX(GROUP_CONCAT(id ORDER BY created_at_ms DESC,id DESC),',',1) FROM app_flow_runs WHERE owner=? AND flow_id IN ("+
		mcpSQLSlots(len(ids))+") GROUP BY flow_id)", append([]any{owner, owner}, ids...)...)
	runs, err := mcpRows(rows, err, scanFlowRunSummary)
	for _, run := range runs {
		out[run.FlowID] = &run
	}
	return out, err
}

// activeRun is the unfinished run holding the product and purpose, if any.
func (s flowStore) activeRun(ctx context.Context, owner, productID, kind string) (*wire.FlowRunSummary, error) {
	run, err := scanFlowRunSummary(s.db.QueryRowContext(ctx, "SELECT "+flowRunColumns+
		" FROM app_flow_runs r JOIN app_flows f ON f.id=r.flow_id WHERE r.active_key=?", owner+"|"+productID+"|"+kind))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &run, err
}

// succeeded reports the flow version of the last run that succeeded (0 for
// none), and whether this version label was released before.
func (s flowStore) succeeded(ctx context.Context, owner string, f flowRow, label string) (version int, released bool, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT version FROM app_flow_runs WHERE flow_id=? AND owner=? AND state=? ORDER BY created_at_ms DESC LIMIT 1",
		f.ID, owner, wire.FlowRunSucceeded).Scan(&version)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	if label == "" || f.Kind != wire.FlowKindRelease {
		return version, false, nil
	}
	err = s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM app_flow_runs WHERE owner=? AND product_id=? AND kind=? AND version_label=? AND state=?)",
		owner, f.ProductID, f.Kind, label, wire.FlowRunSucceeded).Scan(&released)
	return version, released, err
}
