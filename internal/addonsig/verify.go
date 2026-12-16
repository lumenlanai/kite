package addonsig

import (
	"crypto/ed25519"
	"errors"
)

var ErrInvalid = errors.New("plugin_signature_invalid")

// Verify checks a raw detached Ed25519 signature against the trusted keys.
func (keys KeySet) Verify(msg, sig []byte) error {
	for _, key := range keys {
		if len(key) == ed25519.PublicKeySize && ed25519.Verify(key, msg, sig) {
			return nil
		}
	}
	return ErrInvalid
}
