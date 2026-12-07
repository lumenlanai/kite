package relay

import (
	"context"
	"database/sql"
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
