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
	releasedist "github.com/lumenlanai/kite/tools/releasesign/internal/dist"
)

const manifestFile = "manifest.json"
const signatureFile = manifestFile + ".sig"

var errKeyMismatch = errors.New("签名私钥与仓内公钥不配对")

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
	dist := flags.String("dist", "", "release assets directory")
	version := flags.String("version", "", "release tag")
	assets := flags.String("assets", string(releasedist.DesktopAssets), "desktop, release-v3 or programs")
	publicKey := flags.String("public-key", "", "trust only this public key PEM file, for self-built programs")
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
	if *publicKey != "" {
		var err error
		if trustedPEM, err = os.ReadFile(*publicKey); err != nil {
			return err
		}
	}
	trusted, err := release.ParsePublicKeyPEM(trustedPEM)
	if err != nil {
		return err
	}
	if args[0] == "verify" {
		return releasedist.VerifyDist(*dist, *version, trusted, releasedist.AssetSet(*assets))
	}
	if sums == "" || sumsSHA256 == "" {
		return errors.New("releasesign: -sums and -sums-sha256 are required for sign")
	}
	err = sign(*dist, *version, sums, sumsSHA256, getenv, trusted, releasedist.AssetSet(*assets))
	if errors.Is(err, errKeyMismatch) && *publicKey != "" {
		return errors.New("releasesign: the signing key does not match -public-key")
	}
	return err
}

func sign(dist, version, sums, sumsSHA256 string, getenv func(string) string, trusted ed25519.PublicKey, set releasedist.AssetSet) error {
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
	artifacts, err := set.DistDigests(dist)
	if err != nil {
		return err
	}
	if err := set.CheckBuildSums(rawSums, artifacts); err != nil {
		return err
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
		return errKeyMismatch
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
