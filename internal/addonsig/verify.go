package addonsig

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
)

var ErrInvalid = errors.New("plugin_signature_invalid")

// Verify checks a detached Ed25519 signature with the trusted key named by keyID.
func (keys KeySet) Verify(keyID string, msg, sig []byte) error {
	if keyID == "" {
		return ErrInvalid
	}
	for _, key := range keys {
		if key.ID != keyID {
			continue
		}
		if len(key.Public) == ed25519.PublicKeySize && ed25519.Verify(key.Public, msg, sig) {
			return nil
		}
		break
	}
	return ErrInvalid
}

func (keys KeySet) VerifyEnvelope(msg, data []byte) error {
	var envelope struct {
		KeyID string `json:"keyId"`
		Sig   string `json:"sig"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return ErrInvalid
	}
	sig, err := base64.StdEncoding.DecodeString(envelope.Sig)
	if err != nil {
		return ErrInvalid
	}
	return keys.Verify(envelope.KeyID, msg, sig)
}
