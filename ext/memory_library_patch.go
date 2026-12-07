package ext

import (
	"bytes"
	"encoding/json"
	"slices"
	"time"
)

// MemoryLibraryPatchError reports which patch field failed decoding and why.
type MemoryLibraryPatchError struct {
	Field  string
	Reason string
}

func (e *MemoryLibraryPatchError) Error() string { return "memory_field_invalid:" + e.Field }

func memoryLibraryPatchInvalid(field, reason string) *MemoryLibraryPatchError {
	return &MemoryLibraryPatchError{Field: field, Reason: reason}
}

// MemoryLibraryPatch 是 library 的「按字段修改」形态：给了哪个键就改哪个键，没给的保持原值。
// 工具的 memory_write / memory_update 与网页的 PATCH 共用它，只有这一处解码，字段错误也只有这一种说法。
//
// 空串不是「没给」：title / purpose 给 "" = 清空，folder / scene 给 "" = 回到默认值；
// tags 给 [] = 清空；expiresAt / reviewAfter 给 null = 清空。
type MemoryLibraryPatch struct {
	Purpose, Title, Folder, Scene, Kind *string
	Tags                                *[]string
	Repos                               *[]string
	Pinned, Mandatory                   *bool
	ExpiresAt, ReviewAfter              MemoryDatePatch
}

// MemoryDatePatch 区分「没给」「给了 null」「给了时间」。
type MemoryDatePatch struct {
	Set   bool
	Value *time.Time
}

func (p *MemoryLibraryPatch) UnmarshalJSON(raw []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return memoryLibraryPatchInvalid("library", "bad_type")
	}
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	slices.Sort(keys) // 同时有几处错时，每次报的是同一处
	for _, key := range keys {
		field, value := "library."+key, fields[key]
		var err error
		switch key {
		case "purpose":
			p.Purpose, err = patchString(field, value)
		case "title":
			p.Title, err = patchString(field, value)
		case "folder":
			p.Folder, err = patchString(field, value)
		case "scene":
			p.Scene, err = patchString(field, value)
		case "kind":
			p.Kind, err = patchString(field, value)
		case "tags", "repos":
			var list []string
			if json.Unmarshal(value, &list) != nil || list == nil {
				return memoryLibraryPatchInvalid(field, "bad_type")
			}
			if key == "tags" {
				p.Tags = &list
			} else {
				p.Repos = &list
			}
		case "pinned", "mandatory":
			var flag *bool
			if json.Unmarshal(value, &flag) != nil || flag == nil {
				return memoryLibraryPatchInvalid(field, "bad_type")
			}
			if key == "pinned" {
				p.Pinned = flag
			} else {
				p.Mandatory = flag
			}
		case "expiresAt":
			p.ExpiresAt, err = patchDate(field, value)
		case "reviewAfter":
			p.ReviewAfter, err = patchDate(field, value)
		default:
			return memoryLibraryPatchInvalid(field, "unknown")
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func patchString(field string, raw json.RawMessage) (*string, error) {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return nil, memoryLibraryPatchInvalid(field, "bad_type")
	}
	return &value, nil
}

func patchDate(field string, raw json.RawMessage) (MemoryDatePatch, error) {
	if string(bytes.TrimSpace(raw)) == "null" {
		return MemoryDatePatch{Set: true}, nil
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return MemoryDatePatch{}, memoryLibraryPatchInvalid(field, "bad_type")
	}
	at, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return MemoryDatePatch{}, memoryLibraryPatchInvalid(field, "bad_date")
	}
	return MemoryDatePatch{Set: true, Value: &at}, nil
}

// Apply overlays the supplied fields on lib.
func (p MemoryLibraryPatch) Apply(lib MemoryLibrary) MemoryLibrary {
	if p.Purpose != nil {
		lib.Purpose = *p.Purpose
	}
	if p.Title != nil {
		lib.Title = *p.Title
	}
	if p.Folder != nil {
		lib.Folder = *p.Folder
	}
	if p.Scene != nil {
		lib.Scene = *p.Scene
	}
	if p.Kind != nil {
		lib.Kind = *p.Kind
	}
	if p.Tags != nil {
		lib.Tags = slices.Clone(*p.Tags)
	}
	if p.Repos != nil {
		lib.Repos = slices.Clone(*p.Repos)
		lib.SharedFields |= MemoryHasRepos
	}
	if p.Pinned != nil {
		lib.Pinned = *p.Pinned
		lib.SharedFields |= MemoryHasPinned
	}
	if p.Mandatory != nil {
		lib.Mandatory = *p.Mandatory
		lib.SharedFields |= MemoryHasMandatory
	}
	if p.ExpiresAt.Set {
		lib.ExpiresAt = p.ExpiresAt.Value
	}
	if p.ReviewAfter.Set {
		lib.ReviewAfter = p.ReviewAfter.Value
	}
	return lib
}
