package daemon

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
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
	root := filepath.Join(filepath.Dir(p.state.path), "session-deliveries")
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		p.log.Warn("扫描会话送达记录目录失败", zap.Error(err))
		return
	}
	cutoff := now.Add(-endedRecordTTL)
	var candidates []string
	for _, entry := range entries {
		if !entry.IsDir() || len(entry.Name()) != 64 {
			continue
		}
		if _, err := hex.DecodeString(entry.Name()); err != nil {
			continue
		}
		path := filepath.Join(root, entry.Name())
		// ACP continuation uses its own on-disk record, independently of tui-sessions.
		if _, err := os.Lstat(filepath.Join(path, dshStateFile+".json")); !os.IsNotExist(err) {
			continue
		}
		if deliveryTreeOlderThan(path, cutoff) {
			candidates = append(candidates, entry.Name())
		}
	}
	if len(candidates) == 0 {
		return
	}
	data, err := os.ReadFile(p.state.path)
	var persisted []persistedSession
	switch {
	case os.IsNotExist(err):
	case err != nil:
		p.log.Warn("读取会话留存名单失败", zap.Error(err))
		return
	default:
		if err := json.Unmarshal(data, &persisted); err != nil {
			p.log.Warn("解析会话留存名单失败", zap.Error(err))
			return
		}
	}
	retained := make(map[string]bool, len(persisted))
	for _, session := range persisted {
		retained[deliveryDigest(session.SessionID)] = true
	}
	p.mu.Lock()
	for id := range p.sessions {
		retained[deliveryDigest(id)] = true
	}
	for id := range p.starting {
		retained[deliveryDigest(id)] = true
	}
	p.mu.Unlock()
	for _, name := range candidates {
		path := filepath.Join(root, name)
		if retained[name] || !deliveryTreeOlderThan(path, cutoff) {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			p.log.Warn("清理过期会话送达记录失败", zap.Error(err))
		}
	}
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
