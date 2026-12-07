package ext

import (
	"encoding/json"
)

// StoragePlatformData unwraps the platform response envelope when present.
func StoragePlatformData(raw []byte) []byte {
	var e struct {
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(raw, &e) == nil && len(e.Data) > 0 {
		return e.Data
	}
	return raw
}
