package daemon

import (
	"context"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"
)

func (p *ProcSupervisor) runEndedSessionPruner(ctx context.Context) {
	timer := time.NewTimer(5 * time.Minute)
	defer timer.Stop()
	for {
		select {
		case now := <-timer.C:
			p.pruneEndedSessionState(now)
			timer.Reset(24 * time.Hour)
		case <-ctx.Done():
			return
		}
	}
}

func (p *ProcSupervisor) pruneEndedSessionState(now time.Time) {
	if p == nil || p.state == nil || p.state.path == "" {
		return
	}
	base := filepath.Dir(p.state.path)
	root := filepath.Join(base, "session-deliveries")
	entries, err := readEndedStateDir(root)
	if err != nil {
		p.log.Warn("扫描会话送达记录目录失败", zap.Error(err))
		return
	}
	retained := make(map[string]bool)
	for _, id := range p.ResumableSessionIDs() {
		retained[deliveryDigest(id)] = true
	}
	p.mu.Lock()
	for id := range p.sessions {
		retained[deliveryDigest(id)] = true
	}
	for id := range p.starting {
		retained[deliveryDigest(id)] = true
	}
	p.mu.Unlock()

	cutoff := now.Add(-endedRecordTTL)
	keepRecords, removedDirs := make(map[string]bool), make(map[string]bool)
	for digest := range retained {
		keepRecords[digest[:32]] = true
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || !isSessionStateDigest(name, 64) {
			continue
		}
		path := filepath.Join(root, name)
		prefix := name[:32]
		if retained[name] || !deliveryTreeOlderThan(path, cutoff) {
			keepRecords[prefix] = true
			continue
		}
		// Recheck under the lock that admits a start: a session that began starting after the
		// snapshot keeps its state, and none can begin while the directory is removed.
		p.mu.Lock()
		live := false
		for id := range p.starting {
			live = live || deliveryDigest(id) == name
		}
		for id := range p.sessions {
			live = live || deliveryDigest(id) == name
		}
		var err error
		if !live {
			err = os.RemoveAll(path)
		}
		p.mu.Unlock()
		if live {
			keepRecords[prefix] = true
			continue
		}
		if err != nil {
			keepRecords[prefix] = true
			p.log.Warn("清理过期会话送达记录失败", zap.Error(err))
			continue
		}
		removedDirs[prefix] = true
	}
	for _, name := range []string{"dsh-records", "acp-records"} {
		root := filepath.Join(base, name)
		records, err := readEndedStateDir(root)
		if err != nil {
			p.log.Warn("扫描会话记录目录失败", zap.Error(err))
			continue
		}
		for _, record := range records {
			prefix, hasSuffix := strings.CutSuffix(record.Name(), ".jsonl")
			if !hasSuffix || !isSessionStateDigest(prefix, 32) || keepRecords[prefix] {
				continue
			}
			info, err := record.Info()
			if err != nil || !info.Mode().IsRegular() || (!removedDirs[prefix] && !info.ModTime().Before(cutoff)) {
				continue
			}
			if err := os.Remove(filepath.Join(root, record.Name())); err != nil && !os.IsNotExist(err) {
				p.log.Warn("清理过期会话记录失败", zap.Error(err))
			}
		}
	}
}

func readEndedStateDir(path string) ([]os.DirEntry, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("not a session state directory: %s", path)
	}
	return os.ReadDir(path)
}

func isSessionStateDigest(name string, length int) bool {
	if len(name) != length {
		return false
	}
	_, err := hex.DecodeString(name)
	return err == nil
}

func deliveryTreeOlderThan(path string, cutoff time.Time) bool {
	old := true
	err := filepath.WalkDir(path, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.ModTime().Before(cutoff) {
			old = false
			return fs.SkipAll
		}
		return nil
	})
	return err == nil && old
}
