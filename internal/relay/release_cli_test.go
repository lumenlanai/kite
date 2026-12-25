package relay

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lumenlanai/kite/lib/release"
)

func TestReleaseSubcommand(t *testing.T) {
	t.Setenv("KITE_RELAY_EDITION", "solo")
	original := os.Args
	os.Args = []string{"kite-relay", "release", "stable", "v2.8.0"}
	defer func() { os.Args = original }()
	found := false
	for _, command := range startupCommands() {
		found = found || command.Match()
	}
	if !found {
		t.Fatal("release command is absent from relay startup")
	}

	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	trusted := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	dir := t.TempDir()
	const asset = "kite-server-linux-amd64.tar.gz"
	const tag = "v2.8.0"
	body := []byte("test server distribution")
	m := release.Manifest{Version: tag, MinVersion: tag, Artifacts: map[string]string{asset: fmt.Sprintf("%x", sha256.Sum256(body))}}
	raw, err := m.MarshalCanonical()
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string][]byte{asset: body, "manifest.json": raw, "manifest.json.sig": ed25519.Sign(key, raw)} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	verify := []string{"verify", "-dist", dir, "-tag", tag, "-asset", asset}
	for _, test := range []struct {
		name   string
		args   []string
		want   int
		output string
	}{
		{"valid distribution", verify, 0, ""},
		{"tampered distribution", verify, 2, ""},
		{"stable", []string{"stable", "v0.45.0"}, 0, ""},
		{"release candidate", []string{"stable", "v0.45.0-rc1"}, 1, ""},
		{"missing prefix", []string{"stable", "0.45.0"}, 1, ""},
		{"compare", []string{"compare", "v0.45.0-rc1", "v0.45.0"}, 0, "-1\n"},
		{"below floor", []string{"admit", "-tag", "v0.45.1", "-floor", tag}, 3, ""},
		{"automatic downgrade", []string{"admit", "-tag", tag, "-floor", tag, "-current", "v2.8.1"}, 3, ""},
		{"pinned downgrade", []string{"admit", "-tag", tag, "-floor", tag, "-current", "v2.8.1", "-pin"}, 0, ""},
		{"pinned below floor", []string{"admit", "-tag", "v0.45.1", "-floor", tag, "-current", "v2.8.1", "-pin"}, 3, ""},
		{"candidate not asked for", []string{"admit", "-tag", "v2.8.1-rc1", "-floor", tag}, 3, ""},
		{"candidate asked for", []string{"admit", "-tag", "v2.8.1-rc1", "-floor", tag, "-allow-candidate"}, 0, ""},
		{"candidate of the floor", []string{"admit", "-tag", "v2.8.0-rc1", "-floor", tag, "-allow-candidate"}, 3, ""},
		{"other prerelease", []string{"admit", "-tag", "v2.8.1-beta", "-floor", tag, "-allow-candidate"}, 3, ""},
		{"candidate to release", []string{"admit", "-tag", "v2.8.1", "-floor", tag, "-current", "v2.8.1-rc1"}, 0, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.name == "tampered distribution" {
				if err := os.WriteFile(filepath.Join(dir, asset), append(body, '!'), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var stdout, stderr bytes.Buffer
			if got := runRelease(test.args, &stdout, &stderr, trusted); got != test.want || stdout.String() != test.output {
				t.Errorf("exit=%d stdout=%q stderr=%q, want %d %q", got, stdout.String(), stderr.String(), test.want, test.output)
			}
		})
	}
}
