package release

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

// AssetSet identifies the exact assets covered by an OSS release signature.
type AssetSet string

const (
	DesktopAssets   AssetSet = "desktop"
	ReleaseV2Assets AssetSet = "release-v2"
	ServerAsset              = "kite-server-linux-amd64.tar.gz"
)

var desktopAssetNames = []string{
	"kite-daemon-linux-amd64", "kite-daemon-linux-arm64",
	"kite-daemon-darwin-amd64", "kite-daemon-darwin-arm64",
	"kite-daemon-windows-amd64.exe", "kite-daemon-windows-arm64.exe",
}

func (set AssetSet) names() ([]string, error) {
	switch set {
	case DesktopAssets:
		return desktopAssetNames, nil
	case ReleaseV2Assets:
		return append(slices.Clone(desktopAssetNames), ServerAsset), nil
	default:
		return nil, fmt.Errorf("release: unknown asset set %q", set)
	}
}

// DistDigests reads the exact distribution downloaded for signing or full verification.
func (set AssetSet) DistDigests(dir string) (map[string]string, error) {
	names, err := set.names()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		switch entry.Name() {
		case "manifest.json", "manifest.json.sig", "SHA256SUMS":
			continue
		}
		if !slices.Contains(names, entry.Name()) {
			return nil, fmt.Errorf("release: unexpected distribution file %q", entry.Name())
		}
	}
	digests := make(map[string]string, len(names))
	for _, name := range names {
		digest, err := distFileDigest(dir, name)
		if err != nil {
			return nil, err
		}
		digests[name] = digest
	}
	return digests, nil
}

// CheckBuildSums reconciles a signing distribution with the build's SHA256SUMS.
// The six launchers are published separately and are outside the signed asset set.
func (set AssetSet) CheckBuildSums(raw []byte, digests map[string]string) error {
	names, err := set.names()
	if err != nil {
		return err
	}
	launchers := make(map[string]bool, len(desktopAssetNames))
	for _, name := range desktopAssetNames {
		launchers["kite-launcher-"+strings.TrimPrefix(name, "kite-daemon-")] = true
	}
	seen := make(map[string]bool)
	for line := range strings.SplitSeq(strings.TrimSuffix(string(raw), "\n"), "\n") {
		sum, name, ok := strings.Cut(line, "  ")
		if !ok || len(sum) != 64 || strings.ContainsFunc(sum, func(c rune) bool {
			return !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F')
		}) || seen[name] {
			return fmt.Errorf("release: invalid or repeated build checksum for %q", name)
		}
		seen[name] = true
		if launchers[name] {
			continue
		}
		if !slices.Contains(names, name) || !strings.EqualFold(digests[name], sum) {
			return fmt.Errorf("release: invalid build checksum for %q", name)
		}
	}
	for _, name := range names {
		if !seen[name] {
			return fmt.Errorf("release: missing build checksum for %q", name)
		}
	}
	return nil
}

func VerifyDist(dir, tag string, trusted ed25519.PublicKey, set AssetSet) error {
	manifest, err := readDistManifest(dir, tag, trusted)
	if err != nil {
		return err
	}
	digests, err := set.DistDigests(dir)
	if err != nil {
		return err
	}
	if len(manifest.Artifacts) != len(digests) {
		return errors.New("release: signing manifest has the wrong asset count")
	}
	for name, digest := range digests {
		if err := manifest.VerifyArtifact(name, digest); err != nil {
			return err
		}
	}
	return nil
}

func VerifyAsset(dir, tag string, trusted ed25519.PublicKey, name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\\`) {
		return errors.New("release: invalid asset filename")
	}
	manifest, err := readDistManifest(dir, tag, trusted)
	if err != nil {
		return err
	}
	digest, err := distFileDigest(dir, name)
	if err != nil {
		return err
	}
	return manifest.VerifyArtifact(name, digest)
}

func readDistManifest(dir, tag string, trusted ed25519.PublicKey) (*Manifest, error) {
	raw, err := readDistMetadata(dir, "manifest.json", 1<<20)
	if err != nil {
		return nil, err
	}
	sig, err := readDistMetadata(dir, "manifest.json.sig", 64<<10)
	if err != nil {
		return nil, err
	}
	if err := VerifyBytes(trusted, raw, sig); err != nil {
		return nil, err
	}
	manifest, err := ParseManifest(raw)
	if err != nil {
		return nil, err
	}
	if manifest.Version != tag {
		return nil, fmt.Errorf("release: manifest version %q does not match %q", manifest.Version, tag)
	}
	if !utf8.Valid(raw) {
		return nil, errors.New("release: manifest contains invalid UTF-8")
	}
	if err := rejectDistDuplicates(json.NewDecoder(bytes.NewReader(raw))); err != nil {
		return nil, err
	}
	return manifest, nil
}

func rejectDistDuplicates(decoder *json.Decoder) error {
	start, err := decoder.Token()
	if err != nil {
		return err
	}
	switch start {
	case json.Delim('{'):
		seen := map[string]bool{}
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			if !ok || seen[name] {
				return fmt.Errorf("release: duplicate or invalid manifest key %q", name)
			}
			seen[name] = true
			if err := rejectDistDuplicates(decoder); err != nil {
				return err
			}
		}
	case json.Delim('['):
		for decoder.More() {
			if err := rejectDistDuplicates(decoder); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = decoder.Token()
	return err
}

func readDistMetadata(dir, name string, limit int64) ([]byte, error) {
	path, info, err := distRegularFile(dir, name)
	if err != nil {
		return nil, err
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("release: distribution metadata too large: %q", name)
	}
	return os.ReadFile(path)
}

func distFileDigest(dir, name string) (string, error) {
	path, _, err := distRegularFile(dir, name)
	if err != nil {
		return "", err
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	return SHA256Hex(file)
}

func distRegularFile(dir, name string) (string, os.FileInfo, error) {
	path := filepath.Join(dir, name)
	info, err := os.Lstat(path)
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() {
		return "", nil, fmt.Errorf("release: distribution file %q must be regular", name)
	}
	return path, info, nil
}
