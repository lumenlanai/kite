package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shirou/gopsutil/v4/process"
)

var errRuntimeMarkerFailed = errors.New("runtime_marker_failed")

func runtimeRecordName(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\\:")
}

func runtimeNodeExe(dir, goos string) string {
	if goos == "windows" {
		return filepath.Join(dir, "node.exe")
	}
	return filepath.Join(dir, "bin", "node")
}

func runtimeDSHEntry(dir string) string {
	return filepath.Join(dir, "node_modules", "@deepseek-ai", "dsh", "lib", "bin.js")
}

func runtimeSnapshotRoot(nodeDir, dshDir string) (string, error) {
	if !filepath.IsAbs(nodeDir) || !filepath.IsAbs(dshDir) {
		return "", errors.New("runtime directories must be absolute")
	}
	nodeDir, dshDir = filepath.Clean(nodeDir), filepath.Clean(dshDir)
	rt := filepath.Dir(filepath.Dir(nodeDir))
	if filepath.Dir(nodeDir) != filepath.Join(rt, "node") || filepath.Dir(dshDir) != filepath.Join(rt, "dsh") {
		return "", errors.New("runtime directories must be direct generation children")
	}
	return rt, nil
}

// writeRuntimePending persists the launch snapshot before any child can start.
// Callers hold rt/.lock shared. A partially written marker is removed on error.
func writeRuntimePending(rt, pairID string, record runtimeInUseRecord) (path string, err error) {
	if !runtimeRecordName(pairID) {
		return "", errors.New("invalid runtime pair id")
	}
	root, err := runtimeSnapshotRoot(record.NodeDir, record.DSHDir)
	if err != nil || root != filepath.Clean(rt) {
		return "", errors.New("invalid runtime marker directories")
	}
	dir := filepath.Join(rt, ".inuse", pairID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path = filepath.Join(dir, uuid.NewString()+".pending")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	err = json.NewEncoder(f).Encode(record)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return "", errors.Join(err, os.Remove(path))
	}
	return path, nil
}

func runtimeProcessCTime(pid int) (int64, error) {
	p, err := process.NewProcess(int32(pid))
	if err != nil {
		return 0, err
	}
	ctime, err := p.CreateTime()
	if err == nil && ctime <= 0 {
		err = errors.New("missing process creation time")
	}
	return ctime, err
}

// runtimeMarker is an on-disk snapshot. Pending age uses file mtime; formal
// identity uses both PID and process creation time, so a recycled PID is dead.
type runtimeMarker struct {
	Path     string
	Record   runtimeInUseRecord
	Pending  bool
	Modified time.Time
	PID      int
	CTime    int64
}

// readRuntimeMarkers is deliberately fail-closed: malformed/unreadable markers
// abort a collection scan rather than silently dropping a possibly live owner.
// GC holds rt/.lock exclusive while reading and subsequently deleting markers.
func readRuntimeMarkers(rt string, selected ...string) ([]runtimeMarker, error) {
	paths := append([]string(nil), selected...)
	if len(selected) == 0 {
		pairs, err := os.ReadDir(filepath.Join(rt, ".inuse"))
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		for _, pair := range pairs {
			if !pair.IsDir() || !runtimeRecordName(pair.Name()) {
				return nil, errors.New("invalid runtime marker directory")
			}
			dir := filepath.Join(rt, ".inuse", pair.Name())
			entries, err := os.ReadDir(dir)
			if err != nil {
				return nil, err
			}
			for _, entry := range entries {
				paths = append(paths, filepath.Join(dir, entry.Name()))
			}
		}
	}
	var out []runtimeMarker
	for _, path := range paths {
		marker, err := readRuntimeMarker(rt, path)
		if err != nil {
			return nil, err
		}
		out = append(out, marker)
	}
	return out, nil
}

func readRuntimeMarker(rt, path string) (runtimeMarker, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return runtimeMarker{}, err
	}
	if !info.Mode().IsRegular() {
		return runtimeMarker{}, errors.New("invalid runtime marker file")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return runtimeMarker{}, err
	}
	name := filepath.Base(path)
	marker := runtimeMarker{Path: path, Modified: info.ModTime(), Pending: strings.HasSuffix(name, ".pending")}
	if err := json.Unmarshal(b, &marker.Record); err != nil {
		return runtimeMarker{}, err
	}
	root, err := runtimeSnapshotRoot(marker.Record.NodeDir, marker.Record.DSHDir)
	if err != nil || root != filepath.Clean(rt) {
		return runtimeMarker{}, errors.New("invalid runtime marker snapshot")
	}
	if !marker.Pending {
		pid, stamp, ok := strings.Cut(name, "-")
		if !ok {
			return runtimeMarker{}, errors.New("invalid runtime marker identity")
		}
		marker.PID, err = strconv.Atoi(pid)
		if err != nil || marker.PID <= 0 {
			return runtimeMarker{}, errors.New("invalid runtime marker pid")
		}
		marker.CTime, err = strconv.ParseInt(stamp, 10, 64)
		if err != nil || marker.CTime <= 0 {
			return runtimeMarker{}, errors.New("invalid runtime marker ctime")
		}
	}
	return marker, nil
}

// Live takes an injected clock/process lookup for GC's ten-minute pending
// grace and PID reuse checks. Unknown process errors abort GC conservatively.
func (m runtimeMarker) Live(now time.Time, ctime func(int) (int64, error)) (bool, error) {
	if m.Pending {
		return now.Sub(m.Modified) <= 10*time.Minute, nil
	}
	stamp, err := ctime(m.PID)
	if errors.Is(err, process.ErrorProcessNotRunning) || errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("runtime marker process: %w", err)
	}
	return stamp == m.CTime, nil
}
