package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/lumenlanai/kite/internal/addonpins"
	"github.com/lumenlanai/kite/internal/addonsig"
	"github.com/lumenlanai/kite/internal/relay/addon"
)

func main() {
	out := flag.String("out", "", "directory to write the verified plugin packages to")
	flag.Parse()
	if *out == "" || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := preload(*out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func preload(out string) error {
	type pinned struct {
		pin    addonpins.Pin
		source string
	}
	var pins []pinned
	for _, pin := range addonpins.Official {
		pins = append(pins, pinned{pin: pin, source: "official"})
	}
	for _, pin := range addonpins.Apps {
		pins = append(pins, pinned{pin: pin, source: "builtin"})
	}
	for _, item := range pins {
		if item.pin.ReleaseSHA256 == "" {
			return fmt.Errorf("未钉摘要：%s", item.pin.Name)
		}
	}
	out = filepath.Clean(out)
	if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return fmt.Errorf("output directory already exists: %s", out)
		}
		return err
	}
	if err := os.MkdirAll(filepath.Dir(out), 0755); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(filepath.Dir(out), ".addonpreload-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	client := &http.Client{Timeout: time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" || req.URL.Hostname() != "plugins.lumenlan.com" ||
			(req.URL.Port() != "" && req.URL.Port() != "443") || req.URL.User != nil || len(via) >= 10 {
			return errors.New("redirect outside the official plugin origin")
		}
		return nil
	}}
	keys := addonsig.Official()
	for _, item := range pins {
		pin := item.pin
		if err := preloadRelease(client, keys, staging, pin, item.source); err != nil {
			return fmt.Errorf("%s %s: %w", pin.Name, pin.Version, err)
		}
	}
	if err := os.Chmod(staging, 0755); err != nil {
		return err
	}
	return os.Rename(staging, out)
}

func preloadRelease(client *http.Client, keys addonsig.KeySet, out string, pin addonpins.Pin, source string) error {
	address := addon.PackageOrigin + "/v1/packages/" + pin.Name + "/" + pin.Version + "/release.json"
	body, err := fetch(client, address, 1<<20)
	if err != nil {
		return err
	}
	signature, err := fetch(client, address+".sig", 4096)
	if err != nil {
		return err
	}
	release, err := addon.VerifyPinnedRelease(body, signature, pin.Name, pin.Version, pin.ReleaseSHA256, source, keys)
	if err != nil {
		return err
	}
	for _, artifact := range release.Artifacts {
		archive, err := fetch(client, artifact.URL, addon.ArchiveLimit)
		if err != nil {
			return err
		}
		hash := sha256.Sum256(archive)
		digest := hex.EncodeToString(hash[:])
		if digest != artifact.SHA256 {
			return fmt.Errorf("%s: package digest mismatch", artifact.Platform)
		}
		if err := os.WriteFile(filepath.Join(out, digest+".zip"), archive, 0644); err != nil {
			return err
		}
	}
	dir := filepath.Join(out, "releases", pin.Name, pin.Version)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "release.json"), body, 0644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "release.json.sig"), signature, 0644)
}

func fetch(client *http.Client, address string, limit int64) ([]byte, error) {
	response, err := client.Get(address)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", address, response.Status)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err == nil && int64(len(body)) > limit {
		return nil, fmt.Errorf("%s: response exceeds %d bytes", address, limit)
	}
	return body, err
}
