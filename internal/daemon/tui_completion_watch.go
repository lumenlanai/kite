package daemon

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/fsnotify/fsnotify"
)

// closeCompletionWatcher removes subscriptions while the backend is still open. fsnotify 1.9.0's
// kqueue Close marks itself closed before calling Remove, so those removals become no-ops and leave
// the directory/child descriptors open. WatchList becoming empty does not prove kernel cleanup.
func closeCompletionWatcher(w *fsnotify.Watcher) {
	if w == nil {
		return
	}
	for _, path := range w.WatchList() {
		_ = w.Remove(path)
	}
	_ = w.Close()
	// kqueue Close only signals its reader. Join its channel shutdown before session cleanup returns.
	events, errs := w.Events, w.Errors
	for events != nil || errs != nil {
		select {
		case _, ok := <-events:
			if !ok {
				events = nil
			}
		case _, ok := <-errs:
			if !ok {
				errs = nil
			}
		}
	}
}

// beginWatching registers ownership before allocating any native resource. Cleanup may run before
// this goroutine is scheduled; a stopped state must never start a late subscription.
func (state *tuiCompletionWatchState) beginWatching() (<-chan struct{}, chan struct{}) {
	state.watchMu.Lock()
	defer state.watchMu.Unlock()
	if state.watchStopped || state.watchDone != nil {
		return nil, nil
	}
	state.watchStop = make(chan struct{})
	state.watchDone = make(chan struct{})
	return state.watchStop, state.watchDone
}

// stopWatching joins native cleanup before the session's private directory can be removed.
// The source cursor mutex is deliberately separate: exit draining may still scan the source.
func (state *tuiCompletionWatchState) stopWatching() {
	if state == nil {
		return
	}
	state.watchMu.Lock()
	if !state.watchStopped {
		state.watchStopped = true
		if state.watchStop != nil {
			close(state.watchStop)
		}
	}
	done := state.watchDone
	state.watchMu.Unlock()
	if done != nil {
		<-done
	}
}

// watchDirectories only subscribes to exact source directories. A missing private directory must
// select low-frequency scanning, never grow the subscription into a shared ancestor. On kqueue,
// watching that ancestor would open a descriptor for each unrelated direct child.
func (state *tuiCompletionWatchState) watchDirectories(w *fsnotify.Watcher) error {
	state.mu.Lock()
	defer state.mu.Unlock()
	watched := make(map[string]bool)
	for _, path := range w.WatchList() {
		watched[path] = true
	}
	add := func(path string) error {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return &os.PathError{Op: "watch", Path: path, Err: fs.ErrInvalid}
		}
		if watched[path] {
			return nil
		}
		addWatch := state.addWatch
		if addWatch == nil {
			addWatch = func(w *fsnotify.Watcher, path string) error { return w.Add(path) }
		}
		if err := addWatch(w, path); err != nil {
			return err
		}
		watched[path] = true
		return nil
	}
	for _, file := range []string{state.eventFile, state.contextFile} {
		if file != "" {
			if err := add(filepath.Dir(file)); err != nil {
				return err
			}
		}
	}
	if ttySpecFor(state.vendor).outcomeShape != shapeKimiJournal {
		return nil
	}
	if state.kimiDir == "" {
		// Discover through the existing low-frequency scanner, not vendor-wide native subscriptions.
		return fs.ErrNotExist
	}
	if err := add(state.kimiDir); err != nil {
		return err
	}
	for _, dir := range []string{filepath.Join(state.kimiDir, "agents"), filepath.Join(state.kimiDir, "agents", "main")} {
		// The verified session directory observes creation of these optional descendants. None may
		// climb above the session when missing; the scanner also handles late journal creation.
		if err := add(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (state *tuiCompletionWatchState) relevantFileEvent(path string) bool {
	state.mu.Lock()
	defer state.mu.Unlock()
	path = filepath.Clean(path)
	if path == state.eventFile || path == state.contextFile {
		return true
	}
	if ttySpecFor(state.vendor).outcomeShape != shapeKimiJournal {
		return false
	}
	if state.kimiDir != "" {
		return path == state.kimiDir || strings.HasPrefix(path, state.kimiDir+string(filepath.Separator))
	}
	root := kimiSessionsDir()
	return root != "" && (path == root || strings.HasPrefix(path, root+string(filepath.Separator)))
}
