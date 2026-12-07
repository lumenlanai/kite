package relay

import (
	"errors"

	"github.com/lumenlanai/kite/ext"
)

var errAgentKeyConflict = errors.New("conflict")

var errAgentKeyNotFound = errors.New("not_found")

var errAgentKeyInvalid = ext.ErrAgentKeyInvalid
