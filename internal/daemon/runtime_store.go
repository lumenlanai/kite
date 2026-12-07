package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/lumenlanai/kite/lib/runtimedl"
)

type runtimeStoreTreeEntry struct {
	Path, SHA256 string
	Mode         uint32
}

func runtimeStoreTreeDigest(entries []runtimeStoreTreeEntry) (string, error) {
	ordered := append([]runtimeStoreTreeEntry(nil), entries...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Path < ordered[j].Path })
	h := sha256.New()
	previous := ""
	for _, entry := range ordered {
		clean, pathErr := runtimeSafePath(entry.Path)
		if pathErr != nil || clean != entry.Path || strings.Contains(entry.Path, "\\") || entry.Path == "" || entry.Path == previous || (entry.Mode != 0644 && entry.Mode != 0755) {
			return "", fmt.Errorf("invalid tree entry %q", entry.Path)
		}
		previous = entry.Path
		decoded, err := hex.DecodeString(entry.SHA256)
		if err != nil || len(decoded) != sha256.Size || entry.SHA256 != strings.ToLower(entry.SHA256) {
			return "", fmt.Errorf("invalid tree digest for %q", entry.Path)
		}
		if _, err := fmt.Fprintf(h, "%s\tf\t%04o\t%s\n", entry.Path, entry.Mode, entry.SHA256); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// runtimeStoreSeedDigest validates the recorded contents before accepting a
// previous installation as a source for a package object.
func runtimeStoreSeedDigest(root, packagePath string, files []runtimeManifestFile) (string, error) {
	prefix, err := runtimeSafePath(packagePath)
	if err != nil || prefix != packagePath || prefix == "" {
		return "", fmt.Errorf("invalid package path %q", packagePath)
	}
	packageRoot := root
	for _, component := range strings.Split(prefix, "/") {
		packageRoot = filepath.Join(packageRoot, component)
		st, err := os.Lstat(packageRoot)
		if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("invalid seed directory %q", packagePath)
		}
	}
	recorded := make(map[string]bool)
	for _, file := range files {
		if rel, ok := strings.CutPrefix(file.Path, prefix+"/"); ok && !strings.Contains("/"+rel, "/node_modules/") {
			recorded[rel] = true
		}
	}
	if err := filepath.WalkDir(packageRoot, func(name string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if name == packageRoot {
			return nil
		}
		rel, err := filepath.Rel(packageRoot, name)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !recorded[rel] {
			return fmt.Errorf("seed has nonregular or unrecorded entry %q", rel)
		}
		return nil
	}); err != nil {
		return "", err
	}
	var entries []runtimeStoreTreeEntry
	for _, file := range files {
		clean, err := runtimeSafePath(file.Path)
		if err != nil || clean != file.Path || strings.Contains(file.Path, "\\") {
			return "", fmt.Errorf("invalid seed path %q", file.Path)
		}
		rel, ok := strings.CutPrefix(file.Path, prefix+"/")
		if !ok {
			continue
		}
		// A nested node_modules belongs to a different package object.
		if strings.Contains("/"+rel, "/node_modules/") {
			continue
		}
		full := root
		for _, component := range strings.Split(file.Path, "/") {
			full = filepath.Join(full, component)
			part, err := os.Lstat(full)
			if err != nil || part.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("invalid seed path %q", file.Path)
			}
		}
		st, err := os.Lstat(full)
		if err != nil || !st.Mode().IsRegular() {
			return "", fmt.Errorf("invalid seed file %q", file.Path)
		}
		mode := uint32(0644)
		if st.Mode().Perm()&0111 != 0 {
			mode = 0755
		}
		// Windows Stat has no executable bit; retain the verified manifest mode.
		if runtime.GOOS == "windows" {
			mode = file.Mode
		}
		digest, size, err := runtimeHashFile(full)
		if err != nil || digest != file.SHA256 || size != file.Size || mode != file.Mode {
			return "", fmt.Errorf("seed file differs from record: %q", file.Path)
		}
		entries = append(entries, runtimeStoreTreeEntry{Path: rel, SHA256: digest, Mode: mode})
	}
	if len(entries) == 0 {
		return "", fmt.Errorf("seed package empty: %q", packagePath)
	}
	return runtimeStoreTreeDigest(entries)
}

var errRuntimeIndexVersion = errors.New("unsupported runtime index version")

type runtimeIndexObject struct {
	Path       string `json:"path"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
	TreeDigest string `json:"treeDigest"`
}
type runtimeIndex struct {
	Version        int                  `json:"version"`
	BundleSHA256   string               `json:"bundleSha256"`
	ManifestSHA256 string               `json:"manifestSha256"`
	Objects        []runtimeIndexObject `json:"objects"`
}

func runtimeReadIndex(raw []byte) (runtimeIndex, error) {
	var index runtimeIndex
	if err := json.Unmarshal(raw, &index); err != nil {
		return index, err
	}
	if index.Version != 1 {
		return index, errRuntimeIndexVersion
	}
	validSHA := func(value string) bool {
		b, err := hex.DecodeString(value)
		return err == nil && len(b) == sha256.Size && value == strings.ToLower(value)
	}
	if !validSHA(index.BundleSHA256) || !validSHA(index.ManifestSHA256) {
		return index, errors.New("invalid runtime index hashes")
	}
	seen := make(map[string]bool)
	for _, obj := range index.Objects {
		if obj.Path != "." {
			path, err := runtimeSafePath(obj.Path)
			if err != nil || path != obj.Path || strings.Contains(path, "\\") || !strings.HasPrefix(path, "node_modules/") {
				return index, fmt.Errorf("invalid index path %q", obj.Path)
			}
		}
		if seen[obj.Path] || obj.Size <= 0 || !validSHA(obj.SHA256) || !validSHA(obj.TreeDigest) {
			return index, fmt.Errorf("invalid index object %q", obj.Path)
		}
		seen[obj.Path] = true
	}
	if !seen["."] {
		return index, errors.New("missing runtime root object")
	}
	return index, nil
}

// runtimeStoreFile is the on-disk per-object file table. File bytes are stored
// once per content hash and normalized executable bit.
type runtimeStoreFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Mode   uint32 `json:"mode"`
}

type runtimeStore struct {
	downloadRoot string
	root         string
	source       string
	newDownload  runtimedl.Constructor
	notify       func()
	copyOnly     bool
	allowedHosts []string
	now          func() time.Time
	retry        bool
	onFailure    func(error, runtimedl.Client, string)
}

func (s runtimeStore) filePath(entry runtimeStoreFile) (string, error) {
	b, err := hex.DecodeString(entry.SHA256)
	if err != nil || len(b) != sha256.Size || entry.SHA256 != strings.ToLower(entry.SHA256) || (entry.Mode != 0644 && entry.Mode != 0755) {
		return "", errors.New("invalid store file identity")
	}
	return filepath.Join(s.root, "files", fmt.Sprintf("%s-%04o", entry.SHA256, entry.Mode)), nil
}

// putFile only publishes verified regular file bytes. Caller holds the store lock.
func (s runtimeStore) putFile(source string, entry runtimeStoreFile) error {
	dest, err := s.filePath(entry)
	if err != nil {
		return err
	}
	before, err := os.Lstat(source)
	if err != nil || !before.Mode().IsRegular() {
		return errors.New("store source is not regular")
	}
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil || !st.Mode().IsRegular() || !os.SameFile(before, st) {
		return errors.New("store source changed")
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return err
	}
	if current, err := os.Lstat(dest); err == nil {
		if !current.Mode().IsRegular() || (runtime.GOOS != "windows" && current.Mode().Perm() != fs.FileMode(entry.Mode)) {
			return errors.New("invalid existing store file")
		}
		digest, _, err := runtimeHashFile(dest)
		if err != nil || digest != entry.SHA256 {
			return errors.New("existing store file digest mismatch")
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// A verified seed can share its inode with both the library and new install.
	digest, _, err := runtimeHashFile(source)
	if err != nil || digest != entry.SHA256 {
		return errors.New("store source digest mismatch")
	}
	if runtime.GOOS == "windows" || st.Mode().Perm() == fs.FileMode(entry.Mode) {
		if err := os.Link(source, dest); err == nil {
			return nil
		}
	}
	out, err := os.CreateTemp(filepath.Dir(dest), ".store-")
	if err != nil {
		return err
	}
	temp := out.Name()
	defer os.Remove(temp)
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, h), in)
	if err == nil && hex.EncodeToString(h.Sum(nil)) != entry.SHA256 {
		err = errors.New("store source digest mismatch")
	}
	if err == nil {
		err = out.Chmod(fs.FileMode(entry.Mode))
	}
	if err == nil {
		err = out.Sync()
	}
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(temp, dest)
}

// assemble links verified files into an isolated stage, copying if linking is
// unavailable. Every path is checked before it is joined to the stage root.
func (s runtimeStore) assemble(stage string, files []runtimeStoreFile) error {
	for _, entry := range files {
		clean, err := runtimeSafePath(entry.Path)
		if err != nil || clean == "" || clean != entry.Path || strings.Contains(entry.Path, "\\") {
			return fmt.Errorf("invalid assembly path %q", entry.Path)
		}
		source, err := s.filePath(entry)
		if err != nil {
			return err
		}
		st, err := os.Lstat(source)
		if err != nil || !st.Mode().IsRegular() || (runtime.GOOS != "windows" && st.Mode().Perm() != fs.FileMode(entry.Mode)) {
			return fmt.Errorf("invalid stored file %q", entry.Path)
		}
		digest, _, err := runtimeHashFile(source)
		if err != nil || digest != entry.SHA256 {
			return fmt.Errorf("stored file digest mismatch %q", entry.Path)
		}
		rootInfo, err := os.Lstat(stage)
		if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
			return errors.New("invalid assembly stage")
		}
		parts := strings.Split(clean, "/")
		dir := stage
		for _, part := range parts[:len(parts)-1] {
			dir = filepath.Join(dir, part)
			if err := os.Mkdir(dir, 0755); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
			info, err := os.Lstat(dir)
			if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("invalid assembly directory %q", entry.Path)
			}
		}
		dest := filepath.Join(dir, parts[len(parts)-1])
		if !s.copyOnly {
			if err := os.Link(source, dest); err == nil {
				continue
			}
		}
		in, err := os.Open(source)
		if err != nil {
			return err
		}
		out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fs.FileMode(entry.Mode))
		if err != nil {
			in.Close()
			return err
		}
		_, err = io.Copy(out, in)
		if err == nil {
			err = out.Chmod(fs.FileMode(entry.Mode))
		}
		if closeErr := in.Close(); err == nil {
			err = closeErr
		}
		if closeErr := out.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// objectPath accepts SHA-256 or SHA-512 content identities, never paths.
func (s runtimeStore) objectPath(id string) (string, error) {
	raw, err := hex.DecodeString(id)
	if err != nil || (len(raw) != 32 && len(raw) != 64) || id != strings.ToLower(id) {
		return "", errors.New("invalid object identity")
	}
	return filepath.Join(s.root, "objects", id+".json"), nil
}

// importTreeModes records only normalized regular files. Caller holds the store
// lock. Archive modes preserve logical executable bits on Windows.
func (s runtimeStore) importTreeModes(id, root string, modes map[string]uint32) ([]runtimeStoreFile, error) {
	recordPath, err := s.objectPath(id)
	if err != nil {
		return nil, err
	}
	var files []runtimeStoreFile
	err = filepath.WalkDir(root, func(name string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if name == root {
			if !d.IsDir() {
				return errors.New("object root is not a directory")
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return errors.New("object contains a nonregular file")
		}
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		clean, err := runtimeSafePath(rel)
		if err != nil || clean != rel || clean == "" {
			return errors.New("invalid object entry")
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() {
			return errors.New("object entry is not regular")
		}
		mode := uint32(0644)
		if info.Mode().Perm()&0111 != 0 {
			mode = 0755
		}
		if modes != nil {
			mode = modes[rel]
			if mode != 0644 && mode != 0755 {
				return errors.New("missing or invalid archive mode")
			}
		}
		hash, _, err := runtimeHashFile(name)
		if err != nil {
			return err
		}
		entry := runtimeStoreFile{Path: rel, SHA256: hash, Mode: mode}
		if err := s.putFile(name, entry); err != nil {
			return err
		}
		files = append(files, entry)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, errors.New("object has no files")
	}
	if modes != nil && len(modes) != len(files) {
		return nil, errors.New("archive mode table differs from object files")
	}
	if err := os.MkdirAll(filepath.Dir(recordPath), 0700); err != nil {
		return nil, err
	}
	if err := runtimeAtomicJSON(recordPath, files); err != nil {
		return nil, err
	}
	return files, nil
}

func (s runtimeStore) readObject(id string) ([]runtimeStoreFile, error) {
	name, err := s.objectPath(id)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	var files []runtimeStoreFile
	if err := json.Unmarshal(raw, &files); err != nil || len(files) == 0 {
		return nil, errors.New("invalid object record")
	}
	seen := make(map[string]bool, len(files))
	for _, file := range files {
		clean, err := runtimeSafePath(file.Path)
		if err != nil || clean == "" || clean != file.Path || strings.Contains(file.Path, "\\") || seen[clean] {
			return nil, errors.New("invalid object record path")
		}
		seen[clean] = true
		stored, err := s.filePath(file)
		if err != nil {
			return nil, err
		}
		st, err := os.Lstat(stored)
		if err != nil || !st.Mode().IsRegular() {
			return nil, errors.New("object has missing store file")
		}
		hash, _, err := runtimeHashFile(stored)
		if err != nil || hash != file.SHA256 {
			return nil, errors.New("object store file digest mismatch")
		}
	}
	return files, nil
}
