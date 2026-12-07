package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	for _, name := range []string{"success", "wrong key", "missing key", "missing asset", "extra asset", "wrong sums digest", "changed asset"} {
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
			sums := release.SHA256SUMS(assets)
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
			err := run([]string{"sign", "-dist", dir, "-version", tag, "-sums", filepath.Join(dir, "SHA256SUMS"), "-sums-sha256", digest}, getenv, publicKey)
			if name != "success" {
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
			verify := []string{"verify", "-dist", dir, "-version", tag}
			if err := run(verify, func(string) string { t.Fatal("verify read the environment"); return "" }, publicKey); err != nil {
				t.Fatal(err)
			}
			manifest := release.Manifest{Version: tag, MinVersion: tag, Artifacts: assets}
			canonical, err := manifest.MarshalCanonical()
			if err != nil || !bytes.Equal(read(t, filepath.Join(dir, manifestFile)), canonical) {
				t.Fatalf("manifest differs from the six canonical artifacts: %v", err)
			}
			write(changedAsset, []byte("Kite"+changedAsset[4:]))
			checkError(run(verify, getenv, publicKey))
		})
	}
}
