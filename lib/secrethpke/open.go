// Package secrethpke implements the shared key vault HPKE opening primitive.
package secrethpke

import (
	"crypto/ecdh"
	"crypto/hpke"
)

// Recipient constructs the protocol-domain-specific HPKE recipient.
// Callers own and must clear the seed and any returned plaintext.
func Recipient(seed, encapsulated, info []byte) (*hpke.Recipient, error) {
	private, err := hpke.DHKEM(ecdh.X25519()).NewPrivateKey(seed)
	if err != nil {
		return nil, err
	}
	return hpke.NewRecipient(encapsulated, private, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), info)
}

// Open decrypts a key vault ciphertext in the caller-provided protocol domain.
func Open(seed, encapsulated, ciphertext, info, aad []byte) ([]byte, error) {
	recipient, err := Recipient(seed, encapsulated, info)
	if err != nil {
		return nil, err
	}
	return recipient.Open(aad, ciphertext)
}

const RuntimeInfo = "lumenlan/keytail/runtime-release/v1"
const SuiteID = "hpke/0020-0001-0003"

func Seal(publicKey, info, aad, plain []byte) (enc, ciphertext []byte, err error) {
	public, err := hpke.DHKEM(ecdh.X25519()).NewPublicKey(publicKey)
	if err != nil {
		return nil, nil, err
	}
	enc, sender, err := hpke.NewSender(public, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), info)
	if err != nil {
		return nil, nil, err
	}
	ciphertext, err = sender.Seal(aad, plain)
	return enc, ciphertext, err
}
