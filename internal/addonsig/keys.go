package addonsig

import "crypto/ed25519"

type KeySet []ed25519.PublicKey

var officialKeys = KeySet{}

func Official() KeySet {
	keys := make(KeySet, len(officialKeys))
	for i, key := range officialKeys {
		keys[i] = append(ed25519.PublicKey(nil), key...)
	}
	return keys
}
