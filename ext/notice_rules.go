package ext

import (
	"encoding/json"

	"github.com/lumenlanai/kite/wire"
)

// NoticeRule represents the active notification projections a plugin can read.
type NoticeRule struct {
	PublicTarget    func(typ, id string, payload json.RawMessage) (wire.NotificationTarget, json.RawMessage)
	ResolveCategory func(category, typ string) string
}
