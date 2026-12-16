package addonsig

import "crypto/ed25519"

type Key struct {
	ID     string
	Public ed25519.PublicKey
}

type KeySet []Key

var officialKeys = KeySet{}

func Official() KeySet {
	keys := make(KeySet, len(officialKeys))
	for i, key := range officialKeys {
		keys[i] = Key{ID: key.ID, Public: append(ed25519.PublicKey(nil), key.Public...)}
	}
	return keys
}
