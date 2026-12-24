package daemon

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/lib/containerspec"
	"github.com/lumenlanai/kite/wire"
)

type containerArchive struct {
	mu     sync.Mutex
	file   string
	seq    int64
	client *http.Client
}
type containerArchiveRoot struct{ name, directory string }

func containerArchiveRoots(cfg *Config) ([]containerArchiveRoot, containerspec.Spec, error) {
	if !cfg.ContainerMode || cfg.ContainerPurpose == "run" || len(cfg.Agents) != 1 {
		return nil, containerspec.Spec{}, errors.New("snapshot_restore_unsafe")
	}
	spec, ok := containerspec.For(wire.VendorOf(cfg.Agents[0]))
	if !ok {
		return nil, spec, errors.New("snapshot_restore_unsafe")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, spec, err
	}
	roots := make([]containerArchiveRoot, 0, len(spec.Persist))
	for _, original := range spec.Persist {
		physical := original
		if original == "/workspace" {
			physical = cfg.Workspace
		}
		if strings.HasPrefix(original, "/home/kite/") {
			physical = filepath.Join(home, strings.TrimPrefix(original, "/home/kite/"))
		}
		roots = append(roots, containerArchiveRoot{strings.TrimPrefix(original, "/"), physical})
	}
	return roots, spec, nil
}
func containerArchiveExcluded(name string, patterns []string) bool {
	for _, pattern := range patterns {
		if strings.HasPrefix(pattern, "**/") {
			if matched, _ := path.Match(strings.TrimPrefix(pattern, "**/"), path.Base(name)); matched {
				return true
			}
		} else if name == strings.TrimPrefix(pattern, "/") || strings.HasPrefix(name, strings.TrimPrefix(pattern, "/")+"/") {
			return true
		}
	}
	return false
}
func containerHardlinked(info fs.FileInfo) bool {
	value := reflect.ValueOf(info.Sys())
	if value.Kind() == reflect.Pointer {
		value = value.Elem()
	}
	if value.IsValid() && value.Kind() == reflect.Struct {
		n := value.FieldByName("Nlink")
		return n.IsValid() && n.CanUint() && n.Uint() > 1
	}
	return false
}

// The managed agent is quiesced before walking. Root additionally prevents an
// unexpected link replacement from escaping the selected persistent directory.
func containerPathHasLink(name string) bool {
	clean, err := filepath.Abs(name)
	if err != nil {
		return true
	}
	for current := clean; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return true
		}
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			return true
		}
		parent := filepath.Dir(current)
		if parent == current {
			return false
		}
	}
}
func (a *containerArchive) discard() error {
	if a.file == "" {
		return nil
	}
	err := os.Remove(a.file)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		a.file = ""
		return nil
	}
	return err
}
func (a *containerArchive) packWorkspace(ctx context.Context, cfg *Config, seq int64, configDirs ...string) (result wire.ContainerSnapshotResult, err error) {
	roots, spec, err := containerArchiveRoots(cfg)
	if err != nil {
		return result, err
	}
	if err = a.discard(); err != nil {
		return result, err
	}
	file, err := os.CreateTemp("", "kite-container-*.tar.gz")
	if err != nil {
		return result, err
	}
	defer func() {
		_ = file.Close()
		if err != nil {
			_ = os.Remove(file.Name())
		}
	}()
	digest := sha256.New()
	gz := gzip.NewWriter(io.MultiWriter(file, digest))
	archive := tar.NewWriter(gz)
	for _, root := range roots {
		if containerPathHasLink(root.directory) {
			result.Skipped++
			continue
		}
		directory, openErr := os.OpenRoot(root.directory)
		if errors.Is(openErr, fs.ErrNotExist) {
			continue
		}
		if openErr != nil {
			return result, openErr
		}
		walkErr := fs.WalkDir(directory.FS(), ".", func(relative string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			name := root.name
			if relative != "." {
				name += "/" + relative
			}
			if containerArchiveExcluded(name, spec.PersistExclude) {
				if entry.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if !info.IsDir() && (!info.Mode().IsRegular() || containerHardlinked(info)) {
				result.Skipped++
				return nil
			}
			return packContainerEntry(ctx, archive, directory, info, relative, name)
		})
		closeErr := directory.Close()
		if walkErr != nil {
			return result, walkErr
		}
		if closeErr != nil {
			return result, closeErr
		}
	}
	configDir := containerSnapshotConfigDir(cfg, configDirs)
	if configDir != "" {
		if err = packContainerState(ctx, archive, configDir); err != nil {
			return result, err
		}
	}
	if err = archive.Close(); err != nil {
		return result, err
	}
	if err = gz.Close(); err != nil {
		return result, err
	}
	info, err := file.Stat()
	if err != nil {
		return result, err
	}
	result.Bytes = info.Size()
	result.SHA256 = hex.EncodeToString(digest.Sum(nil))
	a.file = file.Name()
	a.seq = seq
	return result, nil
}

func packContainerEntry(ctx context.Context, archive *tar.Writer, directory *os.Root, info fs.FileInfo, relative, name string) error {
	header, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return err
	}
	header.Name = name
	header.Uid, header.Gid, header.Uname, header.Gname = 0, 0, "", ""
	if err := archive.WriteHeader(header); err != nil || info.IsDir() {
		return err
	}
	source, err := directory.Open(relative)
	if err != nil {
		return err
	}
	defer source.Close()
	actual, err := source.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, actual) || !actual.Mode().IsRegular() || containerHardlinked(actual) {
		return errors.New("snapshot_pack_failed")
	}
	written, err := io.Copy(archive, &containerContextReader{ctx, source})
	if err == nil && written != header.Size {
		return errors.New("snapshot_pack_failed")
	}
	return err
}

const containerStatePrefix = "kite-state/"

func containerSnapshotConfigDir(cfg *Config, dirs []string) string {
	if len(dirs) == 0 || len(cfg.Agents) != 1 {
		return ""
	}
	spec, _ := wire.VendorSpecByName(cfg.Agents[0])
	if !spec.HostedRun {
		return ""
	}
	return dirs[0]
}

func containerStateHex(name string, length int) bool {
	if len(name) != length {
		return false
	}
	for _, c := range name {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// containerStateTarget is the complete allowlist for both snapshot directions.
func containerStateTarget(name, configDir string) (containerArchiveRoot, string, int64, bool) {
	relative, prefixed := strings.CutPrefix(name, containerStatePrefix)
	if !prefixed || configDir == "" {
		return containerArchiveRoot{}, "", 0, false
	}
	parts := strings.Split(relative, "/")
	root := containerArchiveRoot{name: "kite-state", directory: configDir}
	switch {
	case len(parts) == 3 && parts[0] == "session-deliveries" && containerStateHex(parts[1], 64) && parts[2] == dshStateFile+".json":
		return root, relative, 40 << 20, true
	case len(parts) == 2 && parts[0] == "dsh-records" && strings.HasSuffix(parts[1], ".jsonl") && containerStateHex(strings.TrimSuffix(parts[1], ".jsonl"), 32):
		return root, relative, dshRecordsMax, true
	default:
		return containerArchiveRoot{}, "", 0, false
	}
}

func containerStateEntries(directory *os.Root) ([]string, error) {
	var entries []string
	for _, subdir := range []string{"session-deliveries", "dsh-records"} {
		if info, err := directory.Lstat(subdir); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		} else if !info.IsDir() {
			continue
		}
		children, err := fs.ReadDir(directory.FS(), subdir)
		if err != nil {
			return nil, err
		}
		for _, child := range children {
			if subdir == "session-deliveries" {
				if child.IsDir() && containerStateHex(child.Name(), 64) {
					entries = append(entries, path.Join(subdir, child.Name(), dshStateFile+".json"))
				}
			} else {
				entries = append(entries, path.Join(subdir, child.Name()))
			}
		}
	}
	return entries, nil
}

func packContainerState(ctx context.Context, archive *tar.Writer, configDir string) error {
	if containerPathHasLink(configDir) {
		return errors.New("snapshot_pack_failed")
	}
	directory, err := os.OpenRoot(configDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer directory.Close()
	entries, err := containerStateEntries(directory)
	if err != nil {
		return err
	}
	for _, name := range entries {
		_, relative, limit, allowed := containerStateTarget(containerStatePrefix+name, configDir)
		if !allowed || containerPathHasLink(filepath.Join(configDir, relative)) {
			continue
		}
		info, err := directory.Lstat(relative)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || containerHardlinked(info) || info.Size() > limit {
			continue
		}
		if err := packContainerEntry(ctx, archive, directory, info, relative, containerStatePrefix+relative); err != nil {
			return err
		}
	}
	return nil
}

type containerContextReader struct {
	ctx    context.Context
	source io.Reader
}

func (r *containerContextReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.source.Read(b)
}
func (a *containerArchive) httpClient() *http.Client {
	if a.client != nil {
		return a.client
	}
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
func containerSignedRequest(ctx context.Context, method, target string, body io.Reader, headers map[string]string) (*http.Request, error) {
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return nil, errors.New("signed_transfer_failed")
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	return req, nil
}

var (
	errContainerUploadExists = errors.New("object already exists")
	containerStorageCode     = regexp.MustCompile(`<Code>([A-Za-z0-9]{1,64})</Code>`)
)

// containerFailureDetail describes a failed step for the relay's log. It leaves out
// the signed address and the names of the user's files.
func containerFailureDetail(err error) string {
	var request *url.Error
	var file *fs.PathError
	switch {
	case errors.As(err, &request):
		err = request.Err
	case errors.As(err, &file):
		err = fmt.Errorf("%s: %w", file.Op, file.Err)
	}
	return redact.SafeRequestError(err)
}

func (a *containerArchive) uploadSnapshot(ctx context.Context, req wire.ContainerSnapshotRequest) error {
	if a.file == "" || a.seq != req.Seq {
		return errors.New("no package for this sequence number")
	}
	if req.ExpiresAt <= time.Now().UnixMilli() {
		return errors.New("upload address expired")
	}
	file, err := os.Open(a.file)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	request, err := containerSignedRequest(ctx, http.MethodPut, req.URL, file, req.Headers)
	if err != nil {
		return err
	}
	request.ContentLength = info.Size()
	response, err := a.httpClient().Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		code := ""
		if match := containerStorageCode.FindSubmatch(body); match != nil {
			code = " " + string(match[1])
		}
		if code == " FileAlreadyExists" {
			return fmt.Errorf("HTTP %d: %w", response.StatusCode, errContainerUploadExists)
		}
		return fmt.Errorf("HTTP %d%s", response.StatusCode, code)
	}
	return a.discard()
}
func containerArchiveTarget(name string, roots []containerArchiveRoot, exclude []string) (containerArchiveRoot, string, bool) {
	name = strings.TrimSuffix(name, "/")
	if name == "" || path.IsAbs(name) || strings.ContainsAny(name, "\\\x00") || path.Clean(name) != name || containerArchiveExcluded(name, exclude) {
		return containerArchiveRoot{}, "", false
	}
	for _, component := range strings.Split(name, "/") {
		if component == ".." || component == "." || component == "" {
			return containerArchiveRoot{}, "", false
		}
	}
	for _, root := range roots {
		if name == root.name {
			return root, ".", true
		}
		if strings.HasPrefix(name, root.name+"/") {
			return root, strings.TrimPrefix(name, root.name+"/"), true
		}
	}
	return containerArchiveRoot{}, "", false
}
func containerReadArchive(file *os.File, visit func(*tar.Header, *tar.Reader) error) error {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	gz, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer gz.Close()
	reader := tar.NewReader(gz)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			_, err = io.Copy(io.Discard, gz)
			return err
		}
		if err != nil {
			return err
		}
		if err = visit(header, reader); err != nil {
			return err
		}
	}
}
func (a *containerArchive) restoreWorkspace(ctx context.Context, cfg *Config, req wire.ContainerSnapshotRequest, configDirs ...string) error {
	roots, spec, err := containerArchiveRoots(cfg)
	if err != nil {
		return err
	}
	if req.Bytes <= 0 || len(req.SHA256) != 64 || req.ExpiresAt <= time.Now().UnixMilli() {
		return errors.New("snapshot_restore_mismatch")
	}
	request, err := containerSignedRequest(ctx, http.MethodGet, req.URL, nil, nil)
	if err != nil {
		return err
	}
	response, err := a.httpClient().Do(request)
	if err != nil {
		return errors.New("snapshot_restore_mismatch")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errors.New("snapshot_restore_mismatch")
	}
	file, err := os.CreateTemp("", "kite-restore-*.tar.gz")
	if err != nil {
		return err
	}
	defer func() { _ = file.Close(); _ = os.Remove(file.Name()) }()
	digest := sha256.New()
	count, err := io.Copy(io.MultiWriter(file, digest), io.LimitReader(&containerContextReader{ctx, response.Body}, req.Bytes+1))
	if err != nil || count != req.Bytes || hex.EncodeToString(digest.Sum(nil)) != req.SHA256 {
		return errors.New("snapshot_restore_mismatch")
	}
	configDir := containerSnapshotConfigDir(cfg, configDirs)
	resolveTarget := func(header *tar.Header) (containerArchiveRoot, string, bool) {
		if strings.HasPrefix(header.Name, containerStatePrefix) {
			root, relative, limit, ok := containerStateTarget(header.Name, configDir)
			return root, relative, ok && header.Typeflag == tar.TypeReg && header.Size <= limit
		}
		return containerArchiveTarget(header.Name, roots, spec.PersistExclude)
	}
	// Validate the complete archive before creating even a directory. Unsafe or
	// truncated input therefore cannot leave a partially restored workspace.
	seen := map[string]byte{}
	err = containerReadArchive(file, func(header *tar.Header, reader *tar.Reader) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		root, relative, ok := resolveTarget(header)
		if !ok || (header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeDir) || header.Linkname != "" || header.Size < 0 || seen[header.Name] != 0 || containerPathHasLink(filepath.Join(root.directory, relative)) {
			return errors.New("snapshot_restore_unsafe")
		}
		for previous, kind := range seen {
			if kind == tar.TypeReg && strings.HasPrefix(header.Name, previous+"/") || header.Typeflag == tar.TypeReg && strings.HasPrefix(previous, header.Name+"/") {
				return errors.New("snapshot_restore_unsafe")
			}
		}
		target := filepath.Join(root.directory, relative)
		if info, err := os.Lstat(target); err == nil {
			if header.Typeflag == tar.TypeReg && (!info.Mode().IsRegular() || containerHardlinked(info)) || header.Typeflag == tar.TypeDir && !info.IsDir() {
				return errors.New("snapshot_restore_unsafe")
			}
		} else if !os.IsNotExist(err) {
			return errors.New("snapshot_restore_unsafe")
		}
		for parent := filepath.Dir(target); parent != filepath.Dir(root.directory) && parent != "."; parent = filepath.Dir(parent) {
			if info, err := os.Lstat(parent); err == nil && !info.IsDir() {
				return errors.New("snapshot_restore_unsafe")
			}
			if parent == root.directory {
				break
			}
		}
		seen[header.Name] = header.Typeflag
		if header.Typeflag == tar.TypeReg {
			n, err := io.Copy(io.Discard, &containerContextReader{ctx, reader})
			if err != nil {
				return err
			}
			if n != header.Size {
				return errors.New("snapshot_restore_unsafe")
			}
		}
		return nil
	})
	if err != nil {
		return errors.New("snapshot_restore_unsafe")
	}
	return containerReadArchive(file, func(header *tar.Header, reader *tar.Reader) error {
		root, relative, _ := resolveTarget(header)
		if err := os.MkdirAll(root.directory, 0700); err != nil {
			return err
		}
		if containerPathHasLink(filepath.Join(root.directory, relative)) {
			return errors.New("snapshot_restore_unsafe")
		}
		directory, err := os.OpenRoot(root.directory)
		if err != nil {
			return err
		}
		defer directory.Close()
		if header.Typeflag == tar.TypeDir {
			return directory.MkdirAll(relative, 0700)
		}
		if err = directory.MkdirAll(filepath.Dir(relative), 0700); err != nil {
			return err
		}
		if strings.HasPrefix(header.Name, containerStatePrefix) {
			return restoreContainerStateEntry(ctx, directory, relative, reader)
		}
		target, err := directory.OpenFile(relative, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(target, &containerContextReader{ctx, reader})
		closeErr := target.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
}
func restoreContainerStateEntry(ctx context.Context, directory *os.Root, relative string, source io.Reader) error {
	var suffix [16]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	staging := relative + "." + hex.EncodeToString(suffix[:])
	target, err := directory.OpenFile(staging, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = directory.Remove(staging) }()
	_, copyErr := io.Copy(target, &containerContextReader{ctx, source})
	if err := errors.Join(copyErr, target.Close()); err != nil {
		return err
	}
	return directory.Rename(staging, relative)
}

func (l *RelayLink) handleContainerSnapshot(req wire.ContainerSnapshotRequest) {
	if !l.cfg.ContainerMode || req.ContainerID != l.cfg.ContainerID {
		l.log.Warn("ignored container management frame")
		return
	}
	if l.containerFiles == nil {
		return
	}
	a := l.containerFiles
	a.mu.Lock()
	defer a.mu.Unlock()
	ctx, cancel := context.WithTimeout(l.ctx, 10*time.Minute)
	defer cancel()
	result := wire.ContainerSnapshotResult{ReqID: req.ReqID, ContainerID: req.ContainerID, Op: req.Op, Seq: req.Seq, Status: "error"}
	configDir := ""
	if l.sup != nil && l.sup.state != nil && l.sup.state.path != "" {
		configDir = filepath.Dir(l.sup.state.path)
	}
	var err error
	switch req.Op {
	case "pack":
		if l.sup != nil {
			if remaining := l.sup.closeForSnapshot(ctx, 15*time.Second); len(remaining) > 0 {
				l.log.Warn("container snapshot session close deadline", zap.Int("remaining", len(remaining)), zap.Strings("sessions", remaining[:min(len(remaining), 8)]))
			}
		}
		result, err = a.packWorkspace(ctx, l.cfg, req.Seq, configDir)
		result.ReqID = req.ReqID
		result.ContainerID = req.ContainerID
		result.Op = req.Op
		result.Seq = req.Seq
		result.Code = "snapshot_pack_failed"
	case "upload":
		err = a.uploadSnapshot(ctx, req)
		result.Code = "snapshot_upload_failed"
		if errors.Is(err, errContainerUploadExists) {
			result.Code = wire.ContainerSnapshotUploadExists
		}
	case "restore":
		err = a.restoreWorkspace(ctx, l.cfg, req, configDir)
		result.Code = "snapshot_restore_mismatch"
		if err != nil && err.Error() == "snapshot_restore_unsafe" {
			result.Code = err.Error()
		}
	case "discard":
		err = a.discard()
	default:
		return
	}
	if err == nil {
		result.Status = "ok"
		result.Code = ""
	} else {
		result.Detail = containerFailureDetail(err)
		l.log.Warn("container snapshot step failed", zap.String("step", req.Op), zap.Int64("seq", req.Seq), zap.String("reason", result.Detail))
	}
	if frame, frameErr := wire.NewFrame(wire.TypeContainerSnapshotResult, result); frameErr == nil {
		l.emit(frame)
	}
}
