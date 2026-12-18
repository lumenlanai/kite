package addonsig

import (
	"crypto/ed25519"
	"encoding/base64"
)

type Key struct {
	ID     string
	Public ed25519.PublicKey
}

type KeySet []Key

var officialKeys = KeySet{
	{ID: "plugin-2026-12", Public: decodeOfficialPublicKey("g08ta/5no97QJtOQDblQIiBTPmPgOA6MERMAsoEdeDQ=")},
}

func decodeOfficialPublicKey(encoded string) ed25519.PublicKey {
	key, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(key) != ed25519.PublicKeySize {
		panic("invalid embedded plugin signing public key")
	}
	return ed25519.PublicKey(key)
}

func Official() KeySet {
	keys := make(KeySet, len(officialKeys))
	for i, key := range officialKeys {
		keys[i] = Key{ID: key.ID, Public: append(ed25519.PublicKey(nil), key.Public...)}
	}
	return keys
}
