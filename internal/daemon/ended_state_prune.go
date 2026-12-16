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
	// Expired state is first moved here under p.mu, then deleted outside it.
	trash := filepath.Join(base, ".ended-state-trash")
	if err := os.RemoveAll(trash); err != nil {
		p.log.Warn("failed to clear leftover pruned session state", zap.Error(err))
		return
	}
	if err := os.MkdirAll(trash, 0o700); err != nil {
		p.log.Warn("failed to prepare pruning of session state", zap.Error(err))
		return
	}
	defer func() {
		if err := os.RemoveAll(trash); err != nil {
			p.log.Warn("failed to delete pruned session state", zap.Error(err))
		}
	}()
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
		// Judge age again right before removal: a session that started and ended after the
		// scan has written fresh state.
		if retained[name] || !deliveryDirExpired(path, cutoff) {
			keepRecords[prefix] = true
			continue
		}
		live, err := p.trashUnlessLive(path, trash, name)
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
			if _, err := p.trashUnlessLive(filepath.Join(root, record.Name()), trash, prefix); err != nil && !os.IsNotExist(err) {
				p.log.Warn("清理过期会话记录失败", zap.Error(err))
			}
		}
	}
}

// trashUnlessLive moves path into trash unless a running or starting session's digest begins
// with prefix. It holds p.mu, the lock that admits a start, for the check and the rename only;
// no session can begin while its state is moved, and deletion happens outside the lock.
func (p *ProcSupervisor) trashUnlessLive(path, trash, prefix string) (live bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id := range p.starting {
		if strings.HasPrefix(deliveryDigest(id), prefix) {
			return true, nil
		}
	}
	for id := range p.sessions {
		if strings.HasPrefix(deliveryDigest(id), prefix) {
			return true, nil
		}
	}
	return false, os.Rename(path, filepath.Join(trash, filepath.Base(filepath.Dir(path))+"."+filepath.Base(path)))
}

// deliveryDirExpired ages a session's delivery directory by the resumable list's own rule: a
// closed state by its ClosedAt; a state that never closed, or no state, by its newest file.
func deliveryDirExpired(path string, cutoff time.Time) bool {
	if st, err := loadDSHState(path); err == nil && !st.ClosedAt.IsZero() {
		return st.ClosedAt.Before(cutoff)
	}
	return deliveryTreeOlderThan(path, cutoff)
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
