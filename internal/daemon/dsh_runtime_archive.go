package daemon

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/lumenlanai/kite/lib/agents"
)

type runtimeManifestFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Mode   uint32 `json:"mode"`
}
type runtimeManifest struct {
	Files []runtimeManifestFile `json:"files"`
}
type runtimeComplete struct {
	ArchiveSHA256  string                `json:"archiveSha256"`
	ManifestSHA256 string                `json:"manifestSha256,omitempty"`
	Files          []runtimeManifestFile `json:"files"`
}

func runtimeSafePath(name string) (string, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	if name == "" || strings.HasPrefix(name, "/") || strings.ContainsAny(name, ":\x00") {
		return "", errors.New("unsafe archive path")
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return "", errors.New("unsafe archive traversal")
		}
	}
	name = path.Clean(name)
	if name == "." {
		return "", nil
	}
	return name, nil
}

// runtimeUnpackMode 决定一份归档里哪些文件进受管目录。
type runtimeUnpackMode int

const (
	// runtimeUnpackAll：归档里的每个普通文件都要（DSH bundle、各家 generic 归档）。
	runtimeUnpackAll runtimeUnpackMode = iota
	// runtimeUnpackNode：官方 Node 归档只留可执行文件与 LICENSE（DSH 的配对 Node）。
	runtimeUnpackNode
	runtimeUnpackPackage
)

// 归档格式只认锁定文件名或调用方显式给的格式，绝不看本地路径：下载缓存的文件名是 <sha256>.part。
const (
	runtimeFormatTarGz = "tar.gz"
	runtimeFormatZip   = "zip"
)

// runtimeArchiveFormat 按锁定文件名判格式；空串 = 不是归档（单文件发布物）。
func runtimeArchiveFormat(name string) string {
	lower := strings.ToLower(name)
	switch {
	case strings.HasSuffix(lower, ".zip"):
		return runtimeFormatZip
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		return runtimeFormatTarGz
	}
	return ""
}

// dshNodeFormat 是 DSH 配对 Node 的格式：官方 Windows 发布物是 zip，其余是 tar.gz（与锁定文件名的校验一致）。
func dshNodeFormat(goos string) string {
	if goos == "windows" {
		return runtimeFormatZip
	}
	return runtimeFormatTarGz
}

// runtimeNodeKeep 报告 Node 归档里（去掉顶层目录后）的一个路径要不要留。
func runtimeNodeKeep(clean, goos string, _ runtimeUnpackMode) bool {
	exe := "bin/node"
	if goos == "windows" {
		exe = "node.exe"
	}
	return clean == exe || clean == "LICENSE"
}

// unpackRuntime never follows archive links. For Node archives only the files
// the mode names enter the managed directory; everything else is discarded.
func unpackRuntime(archive, dest, goos string, mode runtimeUnpackMode, format string, budget int64, maxFiles int) error {
	return unpackRuntimeWithModes(archive, dest, goos, mode, format, budget, maxFiles, nil)
}

// Logical modes come from the verified archive, including on filesystems that
// cannot represent POSIX executable bits. The normal extraction gates still run.
func unpackRuntimeWithModes(archive, dest, goos string, mode runtimeUnpackMode, format string, budget int64, maxFiles int, modes map[string]uint32) error {
	node := mode == runtimeUnpackNode
	if err := os.MkdirAll(dest, 0700); err != nil {
		return err
	}
	var total int64
	count := 0
	seen := map[string]bool{}
	put := func(name string, size int64, fmode os.FileMode, kind byte, r io.Reader) error {
		clean, err := runtimeSafePath(name)
		if err != nil {
			return err
		}
		if clean == "" {
			return nil
		}
		if node {
			// Official archives have one version-platform top-level directory.
			_, rest, ok := strings.Cut(clean, "/")
			if !ok {
				return nil
			}
			clean = rest
			if !runtimeNodeKeep(clean, goos, mode) {
				return nil
			}

		}
		if mode == runtimeUnpackPackage {
			if clean == "package" && kind == tar.TypeDir {
				return nil
			}
			rest, ok := strings.CutPrefix(clean, "package/")
			if !ok || rest == "" {
				return errors.New("npm archive lacks package prefix")
			}
			clean = rest
		}
		if kind == tar.TypeDir {
			return os.MkdirAll(filepath.Join(dest, filepath.FromSlash(clean)), 0755)
		}
		if kind != tar.TypeReg && kind != 0 {
			return errors.New("archive contains link or special file")
		}
		if size < 0 || size > budget-total || count >= maxFiles || seen[clean] {
			return errors.New("archive exceeds locked bounds or duplicates a file")
		}
		seen[clean] = true
		count++
		total += size
		target := filepath.Join(dest, filepath.FromSlash(clean))
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}
		perm := fmode.Perm() & 0644
		if fmode.Perm()&0111 != 0 {
			perm = fmode.Perm() & 0755
		}
		if node && clean == filepath.ToSlash(runtimeNodeExe("", goos)) {
			perm |= 0111
		}
		f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if err != nil {
			return err
		}
		n, err := io.CopyN(f, r, size)
		if err == nil && n != size {
			err = io.ErrUnexpectedEOF
		}
		if err == nil {
			err = f.Sync()
		}
		if e := f.Close(); err == nil {
			err = e
		}
		if err == nil && modes != nil {
			logical := uint32(0644)
			if perm&0111 != 0 {
				logical = 0755
			}
			modes[clean] = logical
		}
		return err
	}
	switch format {
	case runtimeFormatZip, runtimeFormatTarGz:
	default:
		return fmt.Errorf("unknown archive format %q", format)
	}
	if format == runtimeFormatZip {
		zr, err := zip.OpenReader(archive)
		if err != nil {
			return err
		}
		defer func() { _ = zr.Close() }()
		for _, f := range zr.File {
			kind := byte(tar.TypeReg)
			if f.FileInfo().IsDir() {
				kind = tar.TypeDir
			} else if !f.Mode().IsRegular() {
				kind = tar.TypeSymlink
			}
			if f.UncompressedSize64 > uint64(^uint64(0)>>1) {
				return errors.New("archive file too large")
			}
			r, err := f.Open()
			if err != nil {
				return err
			}
			err = put(f.Name, int64(f.UncompressedSize64), f.Mode(), kind, r)
			closeErr := r.Close()
			if err != nil {
				return err
			}
			if closeErr != nil {
				return closeErr
			}
		}
	} else {
		f, err := os.Open(archive)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		gz, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer func() { _ = gz.Close() }()
		tr := tar.NewReader(gz)
		for {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err
			}
			if err := put(h.Name, h.Size, os.FileMode(h.Mode), h.Typeflag, tr); err != nil {
				return err
			}
		}
	}
	if mode == runtimeUnpackNode && count != 2 {
		return errors.New("Node executable or LICENSE missing")
	}

	return nil
}
func runtimeHashFile(name string) (string, int64, error) {
	st, err := os.Lstat(name)
	if err != nil {
		return "", 0, err
	}
	if !st.Mode().IsRegular() {
		return "", 0, errors.New("runtime file is not regular")
	}
	f, err := os.Open(name)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), n, err
}
func verifyRuntimeBundle(dir string, b agents.BundleArtifact) (runtimeComplete, error) {
	file := filepath.Join(dir, ".kite-manifest.json")
	digest, _, err := runtimeHashFile(file)
	if err != nil {
		return runtimeComplete{}, err
	}
	if !strings.EqualFold(digest, b.ManifestSHA256) {
		return runtimeComplete{}, errors.New("runtime manifest digest mismatch")
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return runtimeComplete{}, err
	}
	var manifest runtimeManifest
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		return runtimeComplete{}, err
	}
	if len(manifest.Files)+1 != b.Files {
		return runtimeComplete{}, errors.New("runtime manifest file count mismatch")
	}
	seen := map[string]bool{".kite-manifest.json": true}
	var total int64 = int64(len(raw))
	for _, f := range manifest.Files {
		clean, err := runtimeSafePath(f.Path)
		if err != nil || clean != f.Path || clean == "" || seen[clean] || strings.Contains("/"+clean+"/", "/.bin/") {
			return runtimeComplete{}, errors.New("invalid runtime manifest entry")
		}
		seen[clean] = true
		got, n, err := runtimeHashFile(filepath.Join(dir, filepath.FromSlash(clean)))
		if err != nil {
			return runtimeComplete{}, err
		}
		if n != f.Size || !strings.EqualFold(got, f.SHA256) {
			return runtimeComplete{}, fmt.Errorf("runtime file integrity: %s", clean)
		}
		total += n
	}
	if total != b.UnpackedSize {
		return runtimeComplete{}, errors.New("runtime unpacked size mismatch")
	}
	err = filepath.WalkDir(dir, func(name string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, name)
		if err != nil {
			return err
		}
		if !seen[filepath.ToSlash(rel)] {
			return errors.New("unlisted runtime file")
		}
		return nil
	})
	if err != nil {
		return runtimeComplete{}, err
	}
	return runtimeComplete{ArchiveSHA256: b.SHA256, ManifestSHA256: b.ManifestSHA256, Files: manifest.Files}, nil
}
func nodeRuntimeComplete(dir, goos, digest string) (runtimeComplete, error) {
	c := runtimeComplete{ArchiveSHA256: digest}
	for _, name := range []string{filepath.ToSlash(strings.TrimPrefix(runtimeNodeExe(dir, goos), dir+string(filepath.Separator))), "LICENSE"} {
		hash, size, err := runtimeHashFile(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil {
			return c, err
		}
		c.Files = append(c.Files, runtimeManifestFile{Path: name, SHA256: hash, Size: size})
	}
	return c, nil
}

// checkRuntimeComplete is shared by pair selection, startup checks and repair.
// Quick checks cover the executable, entry, manifest and all native modules.
func checkRuntimeComplete(dir, archiveSHA string, full bool) bool {
	raw, err := os.ReadFile(filepath.Join(dir, ".kite-complete"))
	if err != nil {
		return false
	}
	var c runtimeComplete
	if json.Unmarshal(raw, &c) != nil || len(c.Files) == 0 || c.ArchiveSHA256 == "" {
		return false
	}
	if archiveSHA != "" && !strings.EqualFold(c.ArchiveSHA256, archiveSHA) {
		return false
	}
	if full && c.ManifestSHA256 != "" {
		hash, _, err := runtimeHashFile(filepath.Join(dir, ".kite-manifest.json"))
		if err != nil || !strings.EqualFold(hash, c.ManifestSHA256) {
			return false
		}
	}
	for _, f := range c.Files {
		clean, err := runtimeSafePath(f.Path)
		if err != nil || clean == "" || clean != f.Path {
			return false
		}
		key := clean == "bin/node" || clean == "node.exe" || strings.HasSuffix(clean, ".node") || strings.HasSuffix(clean, "/dsh/lib/bin.js")
		if !full && !key {
			continue
		}
		name := filepath.Join(dir, filepath.FromSlash(clean))
		st, err := os.Lstat(name)
		if err != nil || !st.Mode().IsRegular() || st.Size() != f.Size {
			return false
		}
		if full {
			digest, _, err := runtimeHashFile(name)
			if err != nil || !strings.EqualFold(digest, f.SHA256) {
				return false
			}
		}
	}
	return true
}
