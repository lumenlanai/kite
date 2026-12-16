package daemon

import (
	"os"
	"path/filepath"
	"sort"

	"github.com/lumenlanai/kite/internal/convproj"
)

type codexSubtaskTail struct {
	nativeTail
	meta convproj.CodexMeta
}

// Child discovery reads only bounded metadata, then checks the exact parent
// native ID and workspace. Content shares the parent's per-tick chunk budget.
// Done children stay registered: a followup resumes the same native stream.
func (t *codexPanelTailer) drainSubtasks(budget int) {
	if t.sess == nil || t.sess.convProj == nil || t.path == "" || budget <= 0 {
		return
	}
	parent := codexRolloutIDFromFilename(t.root)
	if parent == "" {
		return
	}
	if t.childTails == nil {
		t.childTails = map[string]*codexSubtaskTail{}
	}
	// A direct child starts beside the parent. Include today's directory for a
	// conversation that crosses midnight, without scanning unrelated older days.
	dirs := []string{filepath.Dir(t.root)}
	today := filepath.Join(codexSessionsDir(), timeNow().Format("2006/01/02"))
	if today != dirs[0] {
		dirs = append(dirs, today)
	}
	var candidates []string
	for _, dir := range dirs {
		entries, err := fsCall(codexPanelReadTimeout, func() ([]os.DirEntry, error) { return os.ReadDir(dir) })
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() && filepath.Ext(entry.Name()) == ".jsonl" {
				candidates = append(candidates, filepath.Join(dir, entry.Name()))
			}
		}
	}
	sort.Strings(candidates)
	if len(candidates) > 0 {
		start := t.childScanCursor % len(candidates)
		for i := 0; i < len(candidates) && i < 16; i++ {
			index := (start + i) % len(candidates)
			t.childScanCursor = index + 1
			path := candidates[index]
			if _, ok := t.childTails[path]; ok {
				continue
			}
			meta, ok := readCodexRolloutMeta(path)
			if !ok || meta.Conv.ParentThreadID != parent || meta.Conv.AgentPath == "" || meta.Conv.ThreadID == "" || codexRolloutIDFromFilename(path) != meta.Conv.ThreadID || !sameWorkspacePath(meta.Cwd, t.workspace) {
				continue
			}
			t.childTails[path] = &codexSubtaskTail{nativeTail: nativeTail{path: path}, meta: meta.Conv}
			t.sess.noteSubtaskFile(meta.Conv.AgentPath, path, meta.Conv.HistoryStartOrdinal)
		}
	}
	paths := make([]string, 0, len(t.childTails))
	for path := range t.childTails {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	if len(paths) == 0 {
		return
	}
	start := t.childCursor % len(paths)
	for i := 0; i < len(paths) && budget > 0; i++ {
		index := (start + i) % len(paths)
		t.childCursor = index + 1
		child := t.childTails[paths[index]]
		if !t.sess.convProj.CodexChildReady(child.meta) {
			continue
		}
		chunk, ok, _ := child.nativeTail.readChunk(codexTailLimits)
		if !ok || len(chunk) == 0 {
			continue
		}
		budget--
		child.splitLines(chunk, nativeSink{line: func(l nativeLine) {
			t.sess.convProj.CodexChildLine(child.meta, convproj.Line{Data: l.Data, Off: l.Start, End: l.End, Slim: l.Slim})
		}, drop: t.sess.convDropped})
	}
}

func codexSubtaskPath(s *ptySession, key string) (path string, startOrdinal int64, ok bool) {
	s.subtask.mu.Lock()
	defer s.subtask.mu.Unlock()
	f, found := s.subtask.files[key]
	return f.path, f.startOrdinal, found
}
