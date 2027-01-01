package addon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"

	"github.com/lumenlanai/kite/internal/addonsig"
)

const PackageOrigin = "https://plugins.lumenlan.com"
const ArchiveLimit = 20 << 20

// VerifyPinnedRelease authenticates the exact release bytes and their signed
// artifact locations, and checks the release comes from source.
func VerifyPinnedRelease(body, signature []byte, name, version, digest, source string, keys addonsig.KeySet) (Release, error) {
	hash := sha256.Sum256(body)
	if hex.EncodeToString(hash[:]) != digest {
		return Release{}, errors.New("release digest mismatch")
	}
	if err := keys.VerifyEnvelope(body, signature); err != nil {
		return Release{}, err
	}
	var release Release
	if err := json.Unmarshal(body, &release); err != nil {
		return Release{}, err
	}
	origin := &url.URL{Scheme: "https", Host: "plugins.lumenlan.com"}
	if release.Name != name || release.Version != version || release.Source != source || !release.valid(origin) {
		return Release{}, errors.New("release does not match the pinned source")
	}
	return release, nil
}
