package addonhost

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// storageFailed reports a local disk failure while laying out a package.
var storageFailed = &CallError{Code: "host_storage_failed"}

// PackageLimit bounds both the compressed and expanded package data handled by the host.
const PackageLimit = 20 << 20

// Unpack verifies the archive digest before extracting regular files into a
// fresh package directory. The caller owns the returned directory.
func Unpack(ctx context.Context, archive []byte, digest, directory string) (string, error) {
	sum := sha256.Sum256(archive)
	if len(archive) > PackageLimit || !strings.EqualFold(hex.EncodeToString(sum[:]), digest) {
		return "", &CallError{Code: "plugin_package_mismatch"}
	}
	pkg, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil || len(pkg.File) > 1024 {
		return "", &CallError{Code: "plugin_package_mismatch"}
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		return "", storageFailed
	}
	root, err := os.MkdirTemp(directory, "package-")
	if err != nil {
		return "", storageFailed
	}
	complete := false
	defer func() {
		if !complete {
			_ = os.RemoveAll(root)
		}
	}()
	seen := make(map[string]bool, len(pkg.File))
	remaining := int64(PackageLimit)
	for _, file := range pkg.File {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		name := strings.TrimSuffix(file.Name, "/")
		native := filepath.FromSlash(name)
		if name == "" || name == "." || path.Clean(name) != name || !filepath.IsLocal(native) ||
			strings.ContainsAny(name, "\\:\x00") || seen[strings.ToLower(name)] {
			return "", &CallError{Code: "plugin_package_mismatch"}
		}
		seen[strings.ToLower(name)] = true
		target := filepath.Join(root, native)
		if file.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0700); err != nil {
				return "", storageFailed
			}
			continue
		}
		if !file.Mode().IsRegular() || file.UncompressedSize64 > uint64(remaining) {
			return "", &CallError{Code: "plugin_package_mismatch"}
		}
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return "", storageFailed
		}
		n, err := extractRegular(file, target, remaining)
		if err != nil {
			var failure *CallError
			if errors.As(err, &failure) {
				return "", err
			}
			return "", storageFailed
		}
		remaining -= n
	}
	complete = true
	return root, nil
}

func extractRegular(file *zip.File, target string, remaining int64) (int64, error) {
	in, err := file.Open()
	if err != nil {
		return 0, err
	}
	defer in.Close()
	mode := fs.FileMode(0600)
	if file.Mode()&0111 != 0 {
		mode |= 0100
	}
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(out, io.LimitReader(in, remaining+1))
	closeErr := out.Close()
	if n > remaining {
		return 0, &CallError{Code: "plugin_package_mismatch"}
	}
	return n, errors.Join(err, closeErr)
}

// PackageServers reads the stdio entries from an unpacked package. The relay
// validates the manifest before authorizing a package; the host additionally
// resolves and confines each executable and working directory at startup.
func PackageServers(root, data, name, version, manifestSHA256 string) (map[string]Spec, error) {
	var plugin struct {
		Name, Version string
		Extensions    struct {
			Kite struct {
				Protocol string `json:"protocol"`
			} `json:"com.lumenlan.kite"`
		} `json:"extensions"`
	}
	body, err := os.ReadFile(filepath.Join(root, "plugin.json"))
	digest := sha256.Sum256(body)
	if err != nil || hex.EncodeToString(digest[:]) != manifestSHA256 ||
		json.Unmarshal(body, &plugin) != nil || plugin.Name != name || plugin.Version != version {
		return nil, &CallError{Code: "plugin_package_mismatch"}
	}
	var config struct {
		Schema  string `json:"$schema"`
		Servers map[string]struct {
			Type, Command, Cwd string
			Args               []string
			Env                json.RawMessage
		} `json:"mcpServers"`
	}
	body, err = os.ReadFile(filepath.Join(root, "mcp.json"))
	if err != nil || json.Unmarshal(body, &config) != nil ||
		config.Schema != "https://agent-plugins.org/schemas/1.0.0/mcp.schema.json" || len(config.Servers) > 2 {
		return nil, &CallError{Code: "plugin_package_mismatch"}
	}
	specs := make(map[string]Spec)
	for name, config := range config.Servers {
		if config.Type != "stdio" {
			continue
		}
		if name == "" || config.Command == "" || len(config.Env) != 0 {
			return nil, &CallError{Code: "plugin_package_mismatch"}
		}
		specs[name] = Spec{Root: root, Data: data, Command: config.Command, Args: config.Args, Cwd: config.Cwd,
			Proxy: proxiedProtocol(plugin.Extensions.Kite.Protocol)}
	}
	return specs, nil
}

// proxiedProtocol reports whether a plugin of this protocol may have the host
// send its requests: every 1.x from 1.2 on.
func proxiedProtocol(protocol string) bool {
	minor, ok := strings.CutPrefix(protocol, "1.")
	n, err := strconv.ParseUint(minor, 10, 64)
	return ok && err == nil && n >= 2
}

// ValidManifestSHA256 checks the lowercase digest required on preparation frames.
func ValidManifestSHA256(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	raw, err := hex.DecodeString(value)
	return err == nil && hex.EncodeToString(raw) == value
}
