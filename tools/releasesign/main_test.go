package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lumenlanai/kite/lib/release"
)

func TestSignWritesVerifiableManifest(t *testing.T) {
	read := func(t *testing.T, path string) []byte {
		t.Helper()
		value, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	devKey := read(t, "../../lib/release/testdata/DEV_ONLY_signing_key.pem")
	publicKey := read(t, "../../lib/release/testdata/release_signing_pubkey.pem")
	_, otherKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(otherKey)
	if err != nil {
		t.Fatal(err)
	}
	wrongKey := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	const tag = "v0.43.0-rc.1"
	const changedAsset = "kite-daemon-linux-amd64"
	for _, name := range []string{"success", "wrong key", "missing key", "missing asset", "extra asset", "wrong sums digest", "changed asset",
		"release-v2", "missing server", "changed server", "duplicate server checksum", "extra server checksum", "no desktop fallback"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name string, data []byte) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), data, 0644); err != nil {
					t.Fatal(err)
				}
			}
			assets := map[string]string{}
			for _, asset := range []string{changedAsset, "kite-daemon-linux-arm64", "kite-daemon-darwin-amd64", "kite-daemon-darwin-arm64", "kite-daemon-windows-amd64.exe", "kite-daemon-windows-arm64.exe"} {
				content := []byte(asset)
				write(asset, content)
				assets[asset] = fmt.Sprintf("%x", sha256.Sum256(content))
			}
			const server = "kite-server-linux-amd64.tar.gz"
			set := "desktop"
			switch name {
			case "release-v2", "missing server", "changed server", "duplicate server checksum", "extra server checksum", "no desktop fallback":
				set = "release-v2"
				if name != "no desktop fallback" {
					write(server, []byte(server))
					assets[server] = fmt.Sprintf("%x", sha256.Sum256([]byte(server)))
				}
			}
			sums := release.SHA256SUMS(assets)
			if set == "release-v2" {
				sums = append(sums, fmt.Appendf(nil, "%064x  kite-launcher-linux-amd64\n", 1)...)
			}
			switch name {
			case "duplicate server checksum":
				sums = append(sums, fmt.Appendf(nil, "%s  %s\n", assets[server], server)...)
			case "extra server checksum":
				sums = append(sums, fmt.Appendf(nil, "%064x  kite-server-linux-arm64.tar.gz\n", 1)...)
			}
			write("SHA256SUMS", sums)
			digest := fmt.Sprintf("%x", sha256.Sum256(sums))
			key := devKey
			switch name {
			case "wrong key":
				key = wrongKey
			case "missing key":
				key = nil
			case "missing asset":
				if err := os.Remove(filepath.Join(dir, changedAsset)); err != nil {
					t.Fatal(err)
				}
			case "extra asset":
				write("kite-daemon-extra", []byte("unexpected"))
			case "wrong sums digest":
				digest = strings.Repeat("0", 64)
			case "changed asset":
				write(changedAsset, []byte("Kite"+changedAsset[4:]))
			case "changed server":
				write(server, []byte(server+"!"))
			case "missing server":
				if err := os.Remove(filepath.Join(dir, server)); err != nil {
					t.Fatal(err)
				}
			}
			getenv := func(name string) string {
				if name == "KITE_RELEASE_SIGNING_KEY" {
					return string(key)
				}
				return ""
			}
			checkError := func(err error) {
				t.Helper()
				if err == nil {
					t.Fatal("expected an error")
				}
				for _, private := range [][]byte{devKey, wrongKey} {
					for line := range strings.SplitSeq(strings.TrimSpace(string(private)), "\n") {
						if strings.Contains(err.Error(), line) {
							t.Fatal("error exposes a private key line")
						}
					}
				}
			}
			err := run([]string{"sign", "-assets", set, "-dist", dir, "-version", tag, "-sums", filepath.Join(dir, "SHA256SUMS"), "-sums-sha256", digest}, getenv, publicKey)
			if name != "success" && name != "release-v2" {
				checkError(err)
				for _, artifact := range []string{manifestFile, signatureFile} {
					if _, err := os.Stat(filepath.Join(dir, artifact)); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("%s should not have been written: %v", artifact, err)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			verify := []string{"verify", "-assets", set, "-dist", dir, "-version", tag}
			if set == "release-v2" {
				checkError(run([]string{"verify", "-assets", "desktop", "-dist", dir, "-version", tag}, getenv, publicKey))
			}
			if err := run(verify, func(string) string { t.Fatal("verify read the environment"); return "" }, publicKey); err != nil {
				t.Fatal(err)
			}
			manifest := release.Manifest{Version: tag, MinVersion: tag, Artifacts: assets}
			canonical, err := manifest.MarshalCanonical()
			if err != nil || !bytes.Equal(read(t, filepath.Join(dir, manifestFile)), canonical) {
				t.Fatalf("manifest differs from the canonical assets: %v", err)
			}
			write(changedAsset, []byte("Kite"+changedAsset[4:]))
			checkError(run(verify, getenv, publicKey))
		})
	}
}

// Run the workflow's actual packaging step against built-file fixtures so CI
// checks the archive and sign input without creating a tag or signing a release.
func TestReleaseWorkflowPackagesSignedDistribution(t *testing.T) {
	read := func(path string) []byte {
		t.Helper()
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	write := func(path string, body []byte, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, mode); err != nil {
			t.Fatal(err)
		}
	}
	workflow := struct {
		Jobs map[string]struct{ Steps []struct{ ID, Run string } }
	}{}
	if err := yaml.Unmarshal(read("../../.github/workflows/release.yml"), &workflow); err != nil {
		t.Fatal(err)
	}
	var build string
	for _, step := range workflow.Jobs["build"].Steps {
		if step.ID == "build" {
			build = step.Run
		}
	}
	if build == "" {
		t.Fatal("release build step missing")
	}
	work := t.TempDir()
	source, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	write(work+"/web/dist/index.html", []byte("<html>Kite</html>"), 0644)
	write(work+"/deployments/nginx/nginx.conf", read("../../deployments/nginx/nginx.conf"), 0644)
	write(work+"/bin/go", []byte(`#!/usr/bin/env bash
set -eu
if [[ "$1" == run ]]; then
  [[ "$#" == 4 && "$2" == ./tools/addonpreload && "$3" == -out ]]
  [[ ! -v GOOS && ! -v GOARCH ]]
  mkdir -p "$4/releases/sample/1.0.0"
  printf 'fixture release\n' > "$4/releases/sample/1.0.0/release.json"
  printf 'fixture signature\n' > "$4/releases/sample/1.0.0/release.json.sig"
  printf 'fixture package\n' > "$4/sample.zip"
  exit 0
fi
[[ "$1" == build && "$2" == -ldflags && "$4" == -o ]]
printf '%s %s %s %s\n' "$GOOS" "$GOARCH" "$3" "$6" > "$5"
chmod +x "$5"
`), 0755)
	write(work+"/bin/git", []byte(`#!/usr/bin/env bash
exec /usr/bin/git -C "$KITE_PACK_SOURCE" "$@"
`), 0755)
	const tag = "v2.8.0"
	cmd := exec.CommandContext(t.Context(), "bash", "-eo", "pipefail", "-c", build)
	cmd.Dir = work
	cmd.Env = append(os.Environ(), "PATH="+work+"/bin:"+os.Getenv("PATH"),
		"KITE_PACK_SOURCE="+source, "RUNNER_TEMP="+work, "GITHUB_OUTPUT="+work+"/output", "RELEASE_TAG="+tag)
	if result, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("packaging step: %v\n%s", err, result)
	}
	output := strings.Split(strings.TrimSpace(string(read(work+"/output"))), "\n")
	if len(output) != 2 || !strings.HasPrefix(output[0], "directory=") || !strings.HasPrefix(output[1], "sums_sha256=") {
		t.Fatalf("unexpected build outputs: %v", output)
	}
	dir := strings.TrimPrefix(output[0], "directory=")
	sumsSHA := strings.TrimPrefix(output[1], "sums_sha256=")
	sumsFile := dir + "/SHA256SUMS"
	if got := fmt.Sprintf("%x", sha256.Sum256(read(sumsFile))); got != sumsSHA {
		t.Fatalf("build digest = %s, want %s", got, sumsSHA)
	}
	if got := strings.Count(string(read(sumsFile)), "\n"); got != 13 {
		t.Fatalf("build checksums = %d, want 13", got)
	}
	const asset = "kite-server-linux-amd64.tar.gz"
	archive, err := gzip.NewReader(bytes.NewReader(read(dir + "/" + asset)))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	want := map[string]string{
		"VERSION": tag + "\n", "web/index.html": "<html>Kite</html>",
		"deployments/nginx/nginx.conf":                          string(read("../../deployments/nginx/nginx.conf")),
		"deployments/testenv/bootstrap.sh":                      string(read("../../deployments/testenv/bootstrap.sh")),
		"kite-relay":                                            "linux amd64 -s -w -X main.relayBuildVersion=v2.8.0 ./cmd/kite-relay\n",
		"addons/preload/releases/sample/1.0.0/release.json":     "fixture release\n",
		"addons/preload/releases/sample/1.0.0/release.json.sig": "fixture signature\n",
		"addons/preload/sample.zip":                             "fixture package\n",
	}
	tr := tar.NewReader(archive)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Uid != 0 || header.Gid != 0 {
			t.Errorf("archive ownership of %s = %d:%d", header.Name, header.Uid, header.Gid)
		}
		if expected, ok := want[header.Name]; ok {
			content, err := io.ReadAll(tr)
			if err != nil || string(content) != expected {
				t.Errorf("archive file %s differs: %v", header.Name, err)
			}
			delete(want, header.Name)
		}
	}
	if len(want) != 0 {
		t.Fatalf("archive missing required paths: %v", want)
	}
	// The sign job downloads only the assets in scope, plus the original SHA256SUMS.
	launchers, err := filepath.Glob(dir + "/kite-launcher-*")
	if err != nil || len(launchers) != 6 {
		t.Fatalf("launcher count %d: %v", len(launchers), err)
	}
	for _, name := range launchers {
		if err := os.Remove(name); err != nil {
			t.Fatal(err)
		}
	}
	pub := read("../../lib/release/testdata/release_signing_pubkey.pem")
	private := read("../../lib/release/testdata/DEV_ONLY_signing_key.pem")
	getenv := func(string) string { return string(private) }
	if err := run([]string{"sign", "-assets", "release-v2", "-dist", dir, "-version", tag, "-sums", sumsFile, "-sums-sha256", sumsSHA}, getenv, pub); err != nil {
		t.Fatal(err)
	}
	manifest, err := release.ParseManifest(read(dir + "/manifest.json"))
	if err != nil || len(manifest.Artifacts) != 7 {
		t.Fatalf("signed assets %#v: %v", manifest, err)
	}
	if err := run([]string{"verify", "-assets", "release-v2", "-dist", dir, "-version", tag}, getenv, pub); err != nil {
		t.Fatal(err)
	}
}
