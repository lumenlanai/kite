package daemon

import (
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"

	"go.uber.org/zap"
)

var errCodexRolloutAmbiguous = errors.New("conversation_detached")
var errCodexClaimConflict = errors.New("claim_conflict")

const (
	codexSyncUnique        = "writer_unique"
	codexSyncSwitched      = "writer_switched"
	codexSyncAbsent        = "writer_absent"
	codexSyncProbeFailed   = "probe_failed"
	codexSyncAmbiguous     = "writers_ambiguous"
	codexSyncClaimConflict = "claim_conflict"
	codexSyncPersistFailed = "persist_failed"
)

func codexMainThread(meta codexRolloutMeta) bool {
	return meta.ParentThreadID == "" && meta.ThreadSource != "subagent" && meta.ThreadSource != "guardian_review" && !meta.SourceSubagent
}

// Only descriptors owned by this PTY process tree are candidates. Workspace,
// mtimes and global session indexes never establish ownership.
func codexActiveRollout(paths []string, workspace string) (string, error) {
	var found string
	for _, path := range paths {
		if !strings.HasPrefix(filepath.Base(path), "rollout-") || !strings.HasSuffix(path, ".jsonl") {
			continue
		}
		meta, ok := readCodexRolloutMeta(path)
		if !ok || meta.ID == "" || meta.ID != codexRolloutIDFromFilename(path) || !codexMainThread(meta) || !sameWorkspacePath(meta.Cwd, workspace) {
			continue
		}
		if found != "" && found != path {
			return "", errCodexRolloutAmbiguous
		}
		found = path
	}
	return found, nil
}

func (t *codexPanelTailer) followActiveRollout(paths []string) error {
	path, err := codexActiveRollout(paths, t.workspace)
	if err != nil {
		return err
	}
	if path == "" {
		return nil
	}
	if path == t.path {
		return nil
	}
	chain := codexRolloutChain(path, t.workspace, true)
	if !t.claimChain(chain) {
		return errCodexClaimConflict
	}
	old := t.path
	meta, _ := readCodexRolloutMeta(path)
	if t.sup != nil {
		if err := t.sup.state.replaceResumeKey(t.sessionID, meta.ID); err != nil {
			return err
		}
	}
	t.root = path
	t.follow(chain, old != "")
	if t.sup != nil {
		t.sup.persistNativeSessionID(t.sessionID, "codex", meta.ID)
		if t.sup.log != nil {
			t.sup.log.Info("Codex 终端切换原生会话，跟随活动 rollout", zap.String("session", t.sessionID), zap.String("nativeSessionId", meta.ID))
		}
	}
	return nil
}

func (t *codexPanelTailer) checkActiveRollout() {
	if t.sess == nil {
		return
	}
	source, ok := t.sess.backend().(interface {
		nativeWritableFiles() ([]nativeWritableFile, error)
	})
	if !ok {
		return
	}
	files, err := source.nativeWritableFiles()
	branch := codexSyncProbeFailed
	oldPath := t.path
	if err == nil {
		missingHandle := false
		for _, file := range files {
			if file.Handle == "" {
				missingHandle = true
				break
			}
		}
		if !missingHandle {
			path, handles, observeErr := codexActiveWriter(files, t.workspace, t.path, t.writerHandles, t.syncPaused)
			switch {
			case observeErr != nil:
				t.writerHandles = handles
				branch, err = codexSyncAmbiguous, observeErr
			case path == "":
				t.writerHandles = handles
				branch = codexSyncAbsent
			default:
				previousHandles := t.writerHandles
				err = t.followActiveFiles(files)
				switch {
				case errors.Is(err, errCodexClaimConflict):
					branch = codexSyncClaimConflict
				case err != nil:
					t.writerHandles = previousHandles
					branch = codexSyncPersistFailed
				case oldPath != "" && oldPath != path:
					branch = codexSyncSwitched
				default:
					branch = codexSyncUnique
				}
			}
		}
	}
	t.noteSync(branch, files, err)
}

func (t *codexPanelTailer) followActiveFiles(files []nativeWritableFile) error {
	path, handles, err := codexActiveWriter(files, t.workspace, t.path, t.writerHandles, t.syncPaused)
	t.writerHandles = handles
	if err != nil {
		return err
	}
	var paths []string
	if path != "" {
		paths = []string{path}
	}
	return t.followActiveRollout(paths)
}

func (t *codexPanelTailer) noteSync(branch string, files []nativeWritableFile, cause error) {
	before := t.syncPaused
	if (branch == codexSyncAmbiguous || branch == codexSyncClaimConflict) && t.path != "" {
		t.syncPaused = true
	}
	if branch == codexSyncUnique || branch == codexSyncSwitched {
		t.syncPaused = false
	}
	now := time.Now()
	pausedMs := int64(0)
	if t.syncPaused && !before {
		t.syncPausedAt = now
	}
	if before && !t.syncPaused && !t.syncPausedAt.IsZero() {
		pausedMs = now.Sub(t.syncPausedAt).Milliseconds()
		t.syncPausedAt = time.Time{}
	}
	if t.sess != nil && (t.syncPaused || branch == codexSyncUnique || branch == codexSyncSwitched) {
		t.sess.nativeRolloutBound.Store(!t.syncPaused && t.path != "")
	}
	if before != t.syncPaused && t.sup != nil {
		atMs := now.UnixMilli()
		if atMs <= t.syncLastAtMs {
			atMs = t.syncLastAtMs + 1
		}
		t.syncLastAtMs = atMs
		state := wire.SyncStateFollowing
		if t.syncPaused {
			state = wire.SyncStatePaused
		}
		t.sup.setSessionSyncState(t.sessionID, state, atMs)
	}
	if t.syncBranch == branch {
		t.syncStreak++
		return
	}
	t.syncBranch, t.syncStreak = branch, 1
	if t.sup != nil && t.sup.log != nil {
		state := wire.SyncStateFollowing
		if t.syncPaused {
			state = wire.SyncStatePaused
		}
		candidates := []string{}
		skipped := map[string]string{}
		for _, file := range files {
			if meta, ok := readCodexRolloutMeta(file.Path); ok && !codexMainThread(meta) {
				skipped[file.Path] = "subagent"
			} else if ok {
				candidates = append(candidates, file.Path)
			}
		}
		fields := []zap.Field{zap.String("event", "codex_sync"), zap.String("session", t.sessionID), zap.String("branch", branch), zap.String("state", state), zap.String("current", t.path), zap.Strings("candidates", candidates), zap.Any("skipped", skipped), zap.Int("streak", t.syncStreak), zap.Int64("pausedMs", pausedMs), zap.Error(cause)}
		if branch == codexSyncAmbiguous || branch == codexSyncClaimConflict || branch == codexSyncPersistFailed {
			t.sup.log.Warn("Codex 对话同步判定", fields...)
		} else {
			t.sup.log.Info("Codex 对话同步判定", fields...)
		}
	}
}

// finishCodexReplay：续接后历史重放完毕。官方接口报这条线程此刻空闲，就把投影里重放出来、没有结尾的
// 那一轮收成「已停下」；忙闲上报本身由协议事件负责（codex_thread_state.go），这里不再另报一轮结束。
func (s *ptySession) finishCodexReplay() {
	if s.convProj == nil {
		return
	}
	s.flushConvLines(true)
	if cs := s.codexProto.Load(); cs == nil || !cs.idle() {
		return
	}
	s.convProj.ReplayInputIdle(time.Now().UnixMilli())
}
