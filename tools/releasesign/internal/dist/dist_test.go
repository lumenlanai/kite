package dist

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/lib/release"
)

func TestVerifySignedDistribution(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, otherKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const tag = "v2.8.0"
	const server = "kite-server-linux-amd64.tar.gz"
	for _, test := range []struct {
		name            string
		distOK, assetOK bool
	}{
		{"release-v3", true, true},
		{"desktop", true, false},
		{"tampered package", false, false},
		{"wrong tag", false, false},
		{"wrong signature", false, false},
		{"missing server file", false, false},
		{"missing manifest entry", false, false},
		{"missing launcher entry", false, true},
		{"extra manifest entry", false, true},
		{"extra file", false, true},
		{"duplicate manifest entry", false, false},
		{"symlink asset", false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(file string, body []byte) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, file), body, 0600); err != nil {
					t.Fatal(err)
				}
			}
			manifest := release.Manifest{Version: tag, MinVersion: tag, Artifacts: map[string]string{}}
			for _, name := range []string{
				"kite-daemon-linux-amd64", "kite-daemon-linux-arm64",
				"kite-daemon-darwin-amd64", "kite-daemon-darwin-arm64",
				"kite-daemon-windows-amd64.exe", "kite-daemon-windows-arm64.exe",
				"kite-launcher-linux-amd64", "kite-launcher-linux-arm64",
				"kite-launcher-darwin-amd64", "kite-launcher-darwin-arm64",
				"kite-launcher-windows-amd64.exe", "kite-launcher-windows-arm64.exe",
				server,
			} {
				if test.name == "desktop" && (name == server || strings.HasPrefix(name, "kite-launcher-")) {
					continue
				}
				content := []byte(name)
				write(name, content)
				manifest.Artifacts[name] = fmt.Sprintf("%x", sha256.Sum256(content))
			}
			set := ReleaseV3Assets
			signer := key
			switch test.name {
			case "desktop":
				set = DesktopAssets
			case "wrong tag":
				manifest.Version = "v2.8.1"
			case "wrong signature":
				signer = otherKey
			case "tampered package":
				write(server, []byte("K"+server[1:]))
			case "missing server file", "symlink asset":
				if err := os.Remove(filepath.Join(dir, server)); err != nil {
					t.Fatal(err)
				}
				if test.name == "symlink asset" {
					write("manifest.json", []byte(server))
					if err := os.Symlink("manifest.json", filepath.Join(dir, server)); err != nil {
						t.Fatal(err)
					}
				}
			case "missing manifest entry":
				delete(manifest.Artifacts, server)
			case "missing launcher entry":
				delete(manifest.Artifacts, "kite-launcher-windows-arm64.exe")
			case "extra manifest entry":
				manifest.Artifacts["kite-server-linux-arm64.tar.gz"] = strings.Repeat("f", 64)
			case "extra file":
				write("kite-server-linux-arm64.tar.gz", []byte("extra"))
			}
			raw, err := manifest.MarshalCanonical()
			if err != nil {
				t.Fatal(err)
			}
			if test.name == "duplicate manifest entry" {
				raw = []byte(strings.Replace(string(raw), `"artifacts":{`,
					`"artifacts":{"kite-server-linux-amd64.tar.gz":"`+strings.Repeat("0", 64)+`",`, 1))
			}
			write("manifest.json", raw)
			write("manifest.json.sig", ed25519.Sign(signer, raw))
			if err := VerifyDist(dir, tag, pub, set); (err == nil) != test.distOK {
				t.Errorf("VerifyDist passed=%v, want %v: %v", err == nil, test.distOK, err)
			}
			if err := release.VerifyAsset(dir, tag, pub, server); (err == nil) != test.assetOK {
				t.Errorf("VerifyAsset passed=%v, want %v: %v", err == nil, test.assetOK, err)
			}
		})
	}
}
