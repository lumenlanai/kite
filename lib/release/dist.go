package release

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

func VerifyAsset(dir, tag string, trusted ed25519.PublicKey, name string) error {
	if !validDistAssetName(name) {
		return errors.New("release: invalid asset filename")
	}
	manifest, err := ReadDistManifest(dir, tag, trusted)
	if err != nil {
		return err
	}
	digest, err := DistFileDigest(dir, name)
	if err != nil {
		return err
	}
	return manifest.VerifyArtifact(name, digest)
}

// ReadDistManifest verifies and parses a distribution's signed manifest for tag.
func ReadDistManifest(dir, tag string, trusted ed25519.PublicKey) (*Manifest, error) {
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

// DistFileDigest returns the SHA-256 digest of a regular file in the distribution.
func DistFileDigest(dir, name string) (string, error) {
	if !validDistAssetName(name) {
		return "", errors.New("release: invalid asset filename")
	}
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

func validDistAssetName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\\`)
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
