package dist

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/lumenlanai/kite/lib/release"
)

// AssetSet identifies the exact assets covered by an OSS release signature.
type AssetSet string

const (
	DesktopAssets   AssetSet = "desktop"
	ReleaseV3Assets AssetSet = "release-v3"
	// ProgramAssets is what a first install downloads: a self-built site signs these.
	ProgramAssets AssetSet = "programs"
	ServerAsset              = "kite-server-linux-amd64.tar.gz"
)

var desktopAssetNames = []string{
	"kite-daemon-linux-amd64", "kite-daemon-linux-arm64",
	"kite-daemon-darwin-amd64", "kite-daemon-darwin-arm64",
	"kite-daemon-windows-amd64.exe", "kite-daemon-windows-arm64.exe",
}

var launcherAssetNames = []string{
	"kite-launcher-linux-amd64", "kite-launcher-linux-arm64",
	"kite-launcher-darwin-amd64", "kite-launcher-darwin-arm64",
	"kite-launcher-windows-amd64.exe", "kite-launcher-windows-arm64.exe",
}

func (set AssetSet) names() ([]string, error) {
	switch set {
	case DesktopAssets:
		return desktopAssetNames, nil
	case ProgramAssets:
		return slices.Concat(desktopAssetNames, launcherAssetNames), nil
	case ReleaseV3Assets:
		return append(slices.Concat(desktopAssetNames, launcherAssetNames), ServerAsset), nil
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
		digest, err := release.DistFileDigest(dir, name)
		if err != nil {
			return nil, err
		}
		digests[name] = digest
	}
	return digests, nil
}

// CheckBuildSums reconciles a signing distribution with the build's SHA256SUMS.
// Launcher lines are skipped only for a set that does not sign the launchers.
func (set AssetSet) CheckBuildSums(raw []byte, digests map[string]string) error {
	names, err := set.names()
	if err != nil {
		return err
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
		if slices.Contains(launcherAssetNames, name) && !slices.Contains(names, name) {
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
	manifest, err := release.ReadDistManifest(dir, tag, trusted)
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
