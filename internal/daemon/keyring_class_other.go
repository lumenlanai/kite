//go:build !linux

package daemon

import (
	"errors"

	"github.com/zalando/go-keyring"
)

var keyringProbe = func() error { return nil }

func classifyKeyringErr(err error) keyringClass {
	if err == nil {
		return keyringOK
	}
	if errors.Is(err, keyring.ErrNotFound) {
		return keyringNotFound
	}
	return keyringOther
}
