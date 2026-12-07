package daemonext

import "crypto/ed25519"

type UpdateChannel struct {
	ReleaseBase   string
	PublicKeys    []ed25519.PublicKey
	RuntimeMirror string
}
