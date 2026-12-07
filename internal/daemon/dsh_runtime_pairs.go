package daemon

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/mod/semver"
)

// runtimePairPolicy contains only the compile-time lock's selection inputs.
// N1 owns the lock format; the installer and resolver pass the same policy.
type runtimePairPolicy struct {
	PairID     string
	LockDigest string
	MinVersion string
	Version    string
}

// selectRuntimePair reads existing pairs only; it never creates a pair/current.
// The caller holds rt/.lock before calling and through launch or mutation.
// complete is the installer's shared readiness check (completion records,
// Node, entry and native files), so selection cannot invent a second manifest.
func selectRuntimePair(rt string, policy runtimePairPolicy, complete func(runtimePairRecord) bool) (runtimePairRecord, string, bool, error) {
	if complete == nil || !semver.IsValid("v"+policy.MinVersion) || !semver.IsValid("v"+policy.Version) || semver.Compare("v"+policy.MinVersion, "v"+policy.Version) > 0 {
		return runtimePairRecord{}, "", false, errors.New("invalid runtime pair selection policy")
	}
	entries, err := os.ReadDir(filepath.Join(rt, "pairs"))
	if errors.Is(err, os.ErrNotExist) {
		return runtimePairRecord{}, "", false, nil
	}
	if err != nil {
		return runtimePairRecord{}, "", false, err
	}
	current, err := os.ReadFile(filepath.Join(rt, "current"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return runtimePairRecord{}, "", false, err
	}
	var candidates []runtimePairRecord
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(rt, "pairs", entry.Name()))
		if err != nil {
			return runtimePairRecord{}, "", false, err
		}
		var record runtimePairRecord
		if json.Unmarshal(data, &record) != nil || !runtimeRecordName(record.PairID) || entry.Name() != record.PairID+".json" || record.InstalledAt.IsZero() || record.LockDigest == "" || !semver.IsValid("v"+record.NodeVersion) || !semver.IsValid("v"+record.DSHVersion) {
			continue
		}
		root, err := runtimeSnapshotRoot(record.NodeDir, record.DSHDir)
		if err != nil || root != filepath.Clean(rt) {
			continue
		}
		if semver.Compare("v"+record.DSHVersion, "v"+policy.MinVersion) < 0 || semver.Compare("v"+record.DSHVersion, "v"+policy.Version) > 0 || !complete(record) {
			continue
		}
		if strings.TrimSpace(string(current)) == record.PairID && record.PairID == policy.PairID && record.LockDigest == policy.LockDigest && record.DSHVersion == policy.Version {
			return record, dshSourceLocked, true, nil
		}
		candidates = append(candidates, record)
	}
	sort.Slice(candidates, func(i, j int) bool {
		cmp := semver.Compare("v"+candidates[i].DSHVersion, "v"+candidates[j].DSHVersion)
		if cmp != 0 {
			return cmp > 0
		}
		if !candidates[i].InstalledAt.Equal(candidates[j].InstalledAt) {
			return candidates[i].InstalledAt.After(candidates[j].InstalledAt)
		}
		return candidates[i].PairID < candidates[j].PairID
	})
	if len(candidates) == 0 {
		return runtimePairRecord{}, "", false, nil
	}
	return candidates[0], dshSourceRetained, true, nil
}

// runtimePairComplete is the fast launch check. Install-time full manifest/hash
// verification remains N2's responsibility; launch never rehashes the bundle.
func runtimePairComplete(r runtimePairRecord, goos string) bool {
	for _, path := range []string{filepath.Join(r.NodeDir, ".kite-complete"), filepath.Join(r.DSHDir, ".kite-complete"), runtimeNodeExe(r.NodeDir, goos), runtimeDSHEntry(r.DSHDir)} {
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
		if path == runtimeNodeExe(r.NodeDir, goos) && goos != "windows" && info.Mode()&0o111 == 0 {
			return false
		}
	}
	return filepath.WalkDir(filepath.Join(r.DSHDir, "node_modules"), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasSuffix(d.Name(), ".node") {
			info, err := os.Stat(path)
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return errors.New("invalid native runtime file")
			}
		}
		return nil
	}) == nil
}
