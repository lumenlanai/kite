package release

import (
	_ "embed"
	"slices"
)

const OSSReleaseBase = "https://github.com/lumenlanai/kite/releases"

//go:embed oss_release_signing_pubkey.pem
var ossPublicKeyPEM []byte

func OSSPublicKeyPEM() []byte { return slices.Clone(ossPublicKeyPEM) }
