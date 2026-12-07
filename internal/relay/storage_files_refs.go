package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

var storageLinkPattern = regexp.MustCompile(`kite-action://[^\s<>"'\]\)]+`)

func storageLinks(text string) []string { return storageLinkPattern.FindAllString(text, -1) }
func storageSyncRefsTx(ctx context.Context, tx *sql.Tx, owner, task, kind, id, text string) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM action_file_refs WHERE owner=? AND task_id=? AND source_kind=? AND source_id=?", owner, task, kind, id); err != nil {
		return err
	}
	for _, link := range storageLinks(text) {
		target, path, v, err := parseActionFileLink(link)
		if err != nil || target != task {
			continue
		}
		if _, err = tx.ExecContext(ctx, "INSERT IGNORE INTO action_file_refs(owner,task_id,target_path,target_version,source_kind,source_id,created_at) VALUES(?,?,?,?,?,?,UTC_TIMESTAMP(6))", owner, task, path, v, kind, id); err != nil {
			return err
		}
	}
	return nil
}
func storageLaneRefsTx(ctx context.Context, tx *sql.Tx, l ActionLane) error {
	for kind, path := range map[string]string{"lane_brief": l.BriefDoc, "lane_report": l.ReportDoc} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM action_file_refs WHERE owner=? AND task_id=? AND source_kind=? AND source_id=?", l.Owner, l.TaskID, kind, l.LaneKey); err != nil {
			return err
		}
		if path != "" {
			if _, err := tx.ExecContext(ctx, "INSERT INTO action_file_refs(owner,task_id,target_path,target_version,source_kind,source_id,created_at) VALUES(?,?,?,0,?,?,UTC_TIMESTAMP(6))", l.Owner, l.TaskID, path, kind, l.LaneKey); err != nil {
				return err
			}
		}
	}
	return nil
}
func storageRefText(v any) string {
	b, _ := json.Marshal(v)
	var text string
	if json.Unmarshal(b, &text) == nil {
		return text
	}
	return string(b)
}

// Backfill locks the same task as each source writer. Its completion marker is
// durable; previews never scan stored documents to infer missing references.
func (p *trashStore) backfillStorageTaskRefs(ctx context.Context, owner, task string) error {
	tx, err := p.connection(ctx).BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	taskOwner, err := lockAgentTaskOwnerTxCA2(ctx, tx, task)
	if err != nil {
		return err
	}
	if taskOwner != owner {
		return storageErr("storage_item_not_found")
	}
	type source struct {
		kind, id, text, path string
		version              int
	}
	sources := []source{}
	for _, spec := range []struct{ kind, query string }{
		{"criterion_evidence", "SELECT id,COALESCE(evidence_json,'') FROM agent_task_criteria WHERE owner=? AND task_id=? AND deleted_at IS NULL"},
		{"submission", "SELECT id,data_json FROM agent_task_work_records WHERE owner=? AND task_id=? AND kind='submission'"},
	} {
		rows, e := tx.QueryContext(ctx, spec.query, owner, task)
		if e != nil {
			return e
		}
		for rows.Next() {
			x := source{kind: spec.kind}
			if e = rows.Scan(&x.id, &x.text); e != nil {
				_ = rows.Close()
				return e
			}
			sources = append(sources, x)
		}
		e = rows.Err()
		_ = rows.Close()
		if e != nil {
			return e
		}
	}
	rows, err := tx.QueryContext(ctx, "SELECT path,version,content FROM agent_task_docs WHERE owner=? AND task_id=? AND state<>'purged'", owner, task)
	if err != nil {
		return err
	}
	for rows.Next() {
		x := source{kind: "doc_link"}
		if err = rows.Scan(&x.path, &x.version, &x.text); err != nil {
			_ = rows.Close()
			return err
		}
		x.id = storageHash([]any{x.path, x.version})
		sources = append(sources, x)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, x := range sources {
		if err = storageSyncRefsTx(ctx, tx, owner, task, x.kind, x.id, x.text); err != nil {
			return err
		}
	}
	rows, err = tx.QueryContext(ctx, "SELECT lane_key,brief_doc,report_doc FROM agent_task_lanes WHERE owner=? AND task_id=?", owner, task)
	if err != nil {
		return err
	}
	lanes := []ActionLane{}
	for rows.Next() {
		l := ActionLane{Owner: owner, TaskID: task}
		if err = rows.Scan(&l.LaneKey, &l.BriefDoc, &l.ReportDoc); err != nil {
			_ = rows.Close()
			return err
		}
		lanes = append(lanes, l)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, l := range lanes {
		if err = storageLaneRefsTx(ctx, tx, l); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, "INSERT IGNORE INTO storage_file_keys(owner,op,idem_key,args_sha,result,created_at) VALUES(?,'refs_backfill',?,'',JSON_OBJECT(),UTC_TIMESTAMP(6))", owner, task)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func storageReferenceReadyTx(ctx context.Context, tx *sql.Tx, owner, task string) error {
	ready, err := storageReferenceIndexed(ctx, tx, owner, task)
	if err != nil {
		return err
	}
	if !ready {
		return storageErr("storage_reference_index_pending")
	}
	return nil
}

func storageReferenceIndexed(ctx context.Context, tx *sql.Tx, owner, task string) (bool, error) {
	var ready bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM storage_file_keys WHERE owner=? AND op='refs_backfill' AND idem_key=?)", owner, task).Scan(&ready)
	return ready, err
}

func storageVersionRefKey(task, path string, version int) string {
	return task + "|" + path + "|" + strconv.Itoa(version)
}

func storageMergeExternal(items []storageFileItem, refs map[string][]storageFileRef) error {
	for n := range items {
		key := storageVersionRefKey(items[n].ActionID, items[n].Path, items[n].Version)
		if extra := refs[key]; len(extra) > 0 {
			if items[n].Kind == "action_file_versions" {
				return storageErr("storage_version_referenced")
			}
			items[n].Refs = append(items[n].Refs, extra...)
		}
	}
	return nil
}

func storageDocStateError(state string) error {
	if state == "trashed" || state == "purging" {
		return storageErr("doc_in_trash")
	}
	if state == "purged" {
		return errDocNotFound
	}
	return nil
}
func storageRefSource(path string, version int) string {
	return storageHash([]any{strings.TrimSpace(path), version})
}
