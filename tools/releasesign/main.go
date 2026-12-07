package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lumenlanai/kite/lib/release"
)

const manifestFile = "manifest.json"
const signatureFile = manifestFile + ".sig"

var desktopAssets = [...]string{
	"kite-daemon-linux-amd64", "kite-daemon-linux-arm64",
	"kite-daemon-darwin-amd64", "kite-daemon-darwin-arm64",
	"kite-daemon-windows-amd64.exe", "kite-daemon-windows-arm64.exe",
}

func main() {
	if err := run(os.Args[1:], os.Getenv, release.OSSPublicKeyPEM()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, getenv func(string) string, trustedPEM []byte) error {
	if len(args) == 0 || (args[0] != "sign" && args[0] != "verify") {
		return errors.New("usage: releasesign (sign|verify) -dist DIR -version TAG")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	dist := flags.String("dist", "", "desktop release assets directory")
	version := flags.String("version", "", "release tag")
	var sums, sumsSHA256 string
	if args[0] == "sign" {
		flags.StringVar(&sums, "sums", "", "build SHA256SUMS file")
		flags.StringVar(&sumsSHA256, "sums-sha256", "", "SHA256SUMS digest from the build job")
	}
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if *dist == "" || *version == "" || flags.NArg() != 0 {
		return errors.New("releasesign: -dist and -version are required")
	}
	if _, err := release.Compare(*version, *version); err != nil {
		return err
	}
	trusted, err := release.ParsePublicKeyPEM(trustedPEM)
	if err != nil {
		return err
	}
	if args[0] == "verify" {
		return verify(*dist, *version, trusted)
	}
	if sums == "" || sumsSHA256 == "" {
		return errors.New("releasesign: -sums and -sums-sha256 are required for sign")
	}
	return sign(*dist, *version, sums, sumsSHA256, getenv, trusted)
}

func sign(dist, version, sums, sumsSHA256 string, getenv func(string) string, trusted ed25519.PublicKey) error {
	rawSums, err := os.ReadFile(sums)
	if err != nil {
		return err
	}
	digest, err := release.SHA256Hex(bytes.NewReader(rawSums))
	if err != nil {
		return err
	}
	if !strings.EqualFold(digest, sumsSHA256) {
		return errors.New("SHA256SUMS does not match the build job digest")
	}
	artifacts, err := assetDigests(dist)
	if err != nil {
		return err
	}
	buildDigests := make(map[string]string, len(artifacts))
	for line := range strings.SplitSeq(string(rawSums), "\n") {
		sum, name, ok := strings.Cut(line, "  ")
		if !ok || !strings.HasPrefix(name, "kite-daemon-") {
			continue
		}
		if _, duplicate := buildDigests[name]; duplicate || !strings.EqualFold(artifacts[name], sum) || sum == "" {
			return fmt.Errorf("invalid build checksum for %s", name)
		}
		buildDigests[name] = sum
	}
	if len(buildDigests) != len(artifacts) {
		return errors.New("SHA256SUMS is missing desktop asset checksums")
	}

	key, err := signingKey(getenv("KITE_RELEASE_SIGNING_KEY"))
	if err != nil {
		return err
	}
	manifest := release.Manifest{Version: version, MinVersion: version, Artifacts: artifacts}
	raw, err := manifest.MarshalCanonical()
	if err != nil {
		return err
	}
	sig := release.SignBytes(key, raw)
	if err := release.VerifyBytes(trusted, raw, sig); err != nil {
		return errors.New("签名私钥与仓内公钥不配对")
	}
	return writeManifest(dist, raw, sig)
}

func signingKey(value string) (ed25519.PrivateKey, error) {
	if value == "" {
		return nil, errors.New("KITE_RELEASE_SIGNING_KEY is required")
	}
	block, _ := pem.Decode([]byte(value))
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New("KITE_RELEASE_SIGNING_KEY must be a PKCS#8 Ed25519 PEM")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	private, ok := key.(ed25519.PrivateKey)
	if err != nil || !ok {
		return nil, errors.New("KITE_RELEASE_SIGNING_KEY must be a PKCS#8 Ed25519 PEM")
	}
	return private, nil
}

func assetDigests(dist string) (map[string]string, error) {
	entries, err := os.ReadDir(dist)
	if err != nil {
		return nil, err
	}
	count := 0
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "kite-daemon-") {
			count++
		}
	}
	if count != len(desktopAssets) {
		return nil, fmt.Errorf("expected %d desktop assets, found %d", len(desktopAssets), count)
	}
	artifacts := make(map[string]string, len(desktopAssets))
	for _, name := range desktopAssets {
		digest, err := fileDigest(filepath.Join(dist, name))
		if err != nil {
			return nil, err
		}
		artifacts[name] = digest
	}
	return artifacts, nil
}

func fileDigest(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("desktop asset is not a regular file: %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return release.SHA256Hex(f)
}

func writeManifest(dir string, raw, sig []byte) error {
	temp, err := os.MkdirTemp(dir, ".manifest-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	if err := os.WriteFile(filepath.Join(temp, manifestFile), raw, 0644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(temp, signatureFile), sig, 0644); err != nil {
		return err
	}
	manifest := filepath.Join(dir, manifestFile)
	if err := os.Rename(filepath.Join(temp, manifestFile), manifest); err != nil {
		return err
	}
	if err := os.Rename(filepath.Join(temp, signatureFile), filepath.Join(dir, signatureFile)); err != nil {
		return errors.Join(err, os.Remove(manifest))
	}
	return nil
}

func verify(dist, version string, trusted ed25519.PublicKey) error {
	raw, err := os.ReadFile(filepath.Join(dist, manifestFile))
	if err != nil {
		return err
	}
	sig, err := os.ReadFile(filepath.Join(dist, signatureFile))
	if err != nil {
		return err
	}
	if err := release.VerifyBytes(trusted, raw, sig); err != nil {
		return err
	}
	manifest, err := release.ParseManifest(raw)
	if err != nil {
		return err
	}
	if manifest.Version != version {
		return fmt.Errorf("manifest version %q does not match %q", manifest.Version, version)
	}
	artifacts, err := assetDigests(dist)
	if err != nil {
		return err
	}
	if len(manifest.Artifacts) != len(artifacts) {
		return errors.New("manifest does not contain exactly the desktop assets")
	}
	for name, digest := range artifacts {
		if err := manifest.VerifyArtifact(name, digest); err != nil {
			return err
		}
	}
	return nil
}
