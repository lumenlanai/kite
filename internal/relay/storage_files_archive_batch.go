package relay

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"sort"
)

// Read archive metadata once and resolve inventory with bounded primary-key batches.
// The preview uses row locks; advisory usage never takes locks or writes state.
func (p *trashStore) storageArchiveItems(ctx context.Context, q queryer, owner, suffix string, args ...any) ([]storageFileItem, error) {
	params := append([]any{owner}, args...)
	rows, err := q.QueryContext(ctx, "SELECT id,session_id,machine_id,state,key_jsonl,key_md,key_meta,purge_after FROM session_archives WHERE account_id=? AND "+suffix, params...)
	if err != nil {
		return nil, err
	}
	items := []storageFileItem{}
	machines := []string{}
	// Inventory is asked per namespace: a grantee's conversation objects sit under the stream owner's keys.
	hashes := map[string][]string{}
	seen := map[string]bool{}
	// The conversation record is derived later and many archives never get one.
	// It is still listed so a purge removes it when present, but its absence from
	// the inventory is a fact about the archive, not an incomplete ledger.
	optional := map[string]bool{}
	for rows.Next() {
		i := storageFileItem{Kind: "archive", Refs: []storageFileRef{}}
		var keys [3]string
		var machineID string
		var until sql.NullTime
		if err = rows.Scan(&i.ID, &i.Path, &machineID, &i.State, &keys[0], &keys[1], &keys[2], &until); err != nil {
			break
		}
		if until.Valid {
			i.PurgeAfter = &until.Time
		}
		recordKey := recordKeyOf(SessionArchive{ID: i.ID, AccountID: owner, MachineID: machineID, SessionID: i.Path, KeyJSONL: keys[0]})
		optional[recordKey] = true
		allKeys := append(keys[:], recordKey)
		for _, key := range allKeys {
			if key != "" {
				i.Keys = append(i.Keys, key)
				hash := storageHash(storageObject{Bucket: p.bucket, Key: key})
				if !seen[hash] {
					seen[hash] = true
					hashes[owner] = append(hashes[owner], hash)
				}
			}
		}
		items = append(items, i)
		machines = append(machines, machineID)
	}
	if err == nil {
		err = rows.Err()
	}
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	if len(items) > 50000 {
		return nil, storageErr("storage_listing_too_large")
	}
	streams, extraKeys, err := storageConvKeys(ctx, q, items, machines)
	if err != nil {
		return nil, err
	}
	for n := range items {
		for _, object := range extraKeys[streams[n].ID] {
			items[n].Keys = append(items[n].Keys, object.key)
			optional[object.key] = object.writing
			hash := storageHash(storageObject{Bucket: p.bucket, Key: object.key})
			if !seen[hash] {
				seen[hash] = true
				hashes[streams[n].Owner] = append(hashes[streams[n].Owner], hash)
			}
		}
	}
	objects := map[string]storageObjectPreview{}
	if p.kinds != nil {
		namespaces := make([]string, 0, len(hashes))
		for namespace := range hashes {
			namespaces = append(namespaces, namespace)
		}
		sort.Strings(namespaces)
		for _, namespace := range namespaces {
			found, err := p.kinds.ArchiveInventory(ctx, q, namespace, hashes[namespace])
			if err != nil {
				return nil, err
			}
			maps.Copy(objects, found)
		}
	} else {
		backend, ok := p.store.(storageHeadStore)
		if !ok {
			return nil, storageErr("storage_usage_unavailable")
		}
		for _, item := range items {
			for _, key := range item.Keys {
				id := storageHash(storageObject{Bucket: p.bucket, Key: key})
				if _, ok := objects[id]; ok {
					continue
				}
				h, e := backend.Head(ctx, key)
				if e != nil {
					return nil, e
				}
				if h.Present {
					objects[id] = storageObjectPreview{ID: id, Bytes: h.Bytes, ETag: h.ETag}
				}
			}
		}
	}
	for n := range items {
		for _, key := range items[n].Keys {
			o, ok := objects[storageHash(storageObject{Bucket: p.bucket, Key: key})]
			if !ok && optional[key] {
				continue
			}
			if !ok {
				return nil, storageErr("storage_usage_unavailable")
			}
			items[n].Objects = append(items[n].Objects, o)
			items[n].Bytes += o.Bytes
			items[n].SHA256 += o.ETag + "|"
		}
	}
	return items, nil
}

type storageConvObject struct {
	key     string
	writing bool
}

// storageConvKeys lists the conversation objects of each archive row. The
// stream is found by session and must sit on the row's machine lineage; its keys
// follow the stream's owner and machine, which for a grantee's session are the
// machine owner's. A row whose stream is on another lineage gets none, and its
// zero stream in the result names no keys.
func storageConvKeys(ctx context.Context, q queryer, items []storageFileItem, machines []string) ([]convStoredStream, map[string][]storageConvObject, error) {
	sessions := make(map[string]bool)
	for _, item := range items {
		if item.Path != "" {
			sessions[item.Path] = true
		}
	}
	found := make(map[string]convStoredStream)
	err := storageConvBatches(slices.Collect(maps.Keys(sessions)), func(in string, values []any) error {
		rows, err := q.QueryContext(ctx, `SELECT session_id,owner,machine_id FROM conv_streams WHERE session_id IN (`+in+`)`, values...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var s convStoredStream
			if err = rows.Scan(&s.ID, &s.Owner, &s.Machine); err != nil {
				return err
			}
			found[s.ID] = s
		}
		return rows.Err()
	})
	if err != nil {
		return nil, nil, err
	}
	terminals := make(map[string]string)
	terminal := func(id string) (string, error) {
		if end, ok := terminals[id]; ok {
			return end, nil
		}
		end, err := machineTerminalTx(ctx, q, id)
		terminals[id] = end
		return end, err
	}
	streams := make([]convStoredStream, len(items))
	matched := make(map[string]convStoredStream)
	for n, item := range items {
		s, ok := found[item.Path]
		if !ok {
			continue
		}
		streamEnd, err := terminal(s.Machine)
		if err != nil {
			return nil, nil, err
		}
		rowEnd, err := terminal(machines[n])
		if err != nil {
			return nil, nil, err
		}
		if streamEnd == rowEnd {
			streams[n], matched[s.ID] = s, s
		}
	}
	keys := make(map[string][]storageConvObject)
	err = storageConvBatches(slices.Collect(maps.Keys(matched)), func(in string, values []any) error {
		rows, err := q.QueryContext(ctx, `SELECT session_id,object_key,index_key,state FROM conv_archive_parts
			WHERE session_id IN (`+in+`) AND state<>'reaping' ORDER BY session_id,part_no`, values...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id, object, index, state string
			if err = rows.Scan(&id, &object, &index, &state); err != nil {
				break
			}
			keys[id] = append(keys[id], storageConvObject{object, state != "ready"}, storageConvObject{index, state != "ready"})
		}
		err = errors.Join(err, rows.Err())
		rows.Close()
		if err != nil {
			return err
		}
		rows, err = q.QueryContext(ctx, `SELECT session_id,blob_id,writer_id,state FROM conv_blobs
			WHERE session_id IN (`+in+`) AND state<>'reaping' ORDER BY session_id,blob_id`, values...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var sid, id, writer, state string
			if err = rows.Scan(&sid, &id, &writer, &state); err != nil {
				return err
			}
			keys[sid] = append(keys[sid], storageConvObject{convBlobKey(matched[sid], id, writer), state != "ready"})
		}
		return rows.Err()
	})
	return streams, keys, err
}

// storageConvBatches runs read in sorted session batches of 100.
func storageConvBatches(ids []string, read func(in string, values []any) error) error {
	sort.Strings(ids)
	for len(ids) > 0 {
		n := min(len(ids), 100)
		in, values := archiveIDPlaceholders(ids[:n])
		ids = ids[n:]
		if err := read(in, values); err != nil {
			return err
		}
	}
	return nil
}
