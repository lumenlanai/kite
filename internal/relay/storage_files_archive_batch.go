package relay

import (
	"context"
	"database/sql"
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
	hashes := []string{}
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
					hashes = append(hashes, hash)
				}
			}
		}
		items = append(items, i)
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
	extraKeys, err := storageConvKeys(ctx, q, owner, items)
	if err != nil {
		return nil, err
	}
	for n := range items {
		for _, object := range extraKeys[items[n].Path] {
			items[n].Keys = append(items[n].Keys, object.key)
			optional[object.key] = object.writing
			hash := storageHash(storageObject{Bucket: p.bucket, Key: object.key})
			if !seen[hash] {
				seen[hash] = true
				hashes = append(hashes, hash)
			}
		}
	}
	var objects map[string]storageObjectPreview
	if p.kinds != nil {
		objects, err = p.kinds.ArchiveInventory(ctx, q, owner, hashes)
		if err != nil {
			return nil, err
		}
	} else {
		backend, ok := p.store.(storageHeadStore)
		if !ok {
			return nil, storageErr("storage_usage_unavailable")
		}
		objects = map[string]storageObjectPreview{}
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

func storageConvKeys(ctx context.Context, q queryer, owner string, items []storageFileItem) (map[string][]storageConvObject, error) {
	sessions := make(map[string]bool)
	for _, item := range items {
		if item.Path != "" {
			sessions[item.Path] = true
		}
	}
	ids := make([]string, 0, len(sessions))
	for id := range sessions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	keys := make(map[string][]storageConvObject)
	for len(ids) > 0 {
		n := min(len(ids), 100)
		in, values := archiveIDPlaceholders(ids[:n])
		ids = ids[n:]
		params := append([]any{owner}, values...)
		rows, err := q.QueryContext(ctx, `SELECT p.session_id,p.object_key,p.index_key,p.state
			FROM conv_archive_parts p JOIN conv_streams s ON s.session_id=p.session_id
			WHERE s.owner=? AND p.session_id IN (`+in+`) AND p.state<>'reaping' ORDER BY p.session_id,p.part_no`, params...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, object, index, state string
			if err = rows.Scan(&id, &object, &index, &state); err != nil {
				break
			}
			keys[id] = append(keys[id], storageConvObject{object, state != "ready"}, storageConvObject{index, state != "ready"})
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return nil, err
		}
		rows, err = q.QueryContext(ctx, `SELECT b.session_id,s.machine_id,b.blob_id,b.writer_id,b.state
			FROM conv_blobs b JOIN conv_streams s ON s.session_id=b.session_id
			WHERE s.owner=? AND b.session_id IN (`+in+`) AND b.state<>'reaping' ORDER BY b.session_id,b.blob_id`, params...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			s := convStoredStream{Owner: owner}
			var id, writer, state string
			if err = rows.Scan(&s.ID, &s.Machine, &id, &writer, &state); err != nil {
				break
			}
			keys[s.ID] = append(keys[s.ID], storageConvObject{convBlobKey(s, id, writer), state != "ready"})
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return keys, nil
}
