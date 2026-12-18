package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/lumenlanai/kite/wire"
)

const (
	fileTreeWatchMax   = 32
	fileTreeWatchLease = 90 * time.Second
	fileTreeWatchBatch = 300 * time.Millisecond
)

func fileTreeVersion(entries []wire.FileEntry) string {
	ordered := make([]wire.FileEntry, len(entries))
	copy(ordered, entries)
	slices.SortFunc(ordered, func(a, b wire.FileEntry) int { return strings.Compare(a.Name, b.Name) })
	raw, _ := json.Marshal(ordered)
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:8])
}

type treeSubscription struct {
	until time.Time
	path  string // root and relative path as requested, NUL-separated
}

type watchedTreeDir struct {
	request   wire.FileTreeRequest
	abs       string
	entries   []wire.FileEntry
	version   string
	subs      map[string]treeSubscription
	lastRenew time.Time
	done      chan struct{}
}

type treeWatcher struct {
	mu      sync.Mutex
	max     int
	emit    func(wire.FileTreeDelta)
	send    func(wire.Frame)
	dirs    map[string]*watchedTreeDir
	watchID map[string]*watchedTreeDir
	pending map[string]uint64
	seq     uint64
	closed  bool
}

func newTreeWatcher(max int, emit func(wire.FileTreeDelta)) *treeWatcher {
	return &treeWatcher{max: max, emit: emit, dirs: make(map[string]*watchedTreeDir),
		watchID: make(map[string]*watchedTreeDir), pending: make(map[string]uint64)}
}

// begin orders an asynchronous directory read against a later unwatch.
func (w *treeWatcher) begin(watchID string) uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0
	}
	w.seq++
	w.pending[watchID] = w.seq
	return w.seq
}

func (w *treeWatcher) watch(req wire.FileTreeRequest, abs string, entries []wire.FileEntry, version string, ticket uint64) {
	w.mu.Lock()
	if w.closed || ticket == 0 || ticket != w.pending[req.WatchID] {
		w.mu.Unlock()
		return
	}
	delete(w.pending, req.WatchID)
	if abs == "" {
		// A failed read only answers this request. A renewal of the same
		// directory keeps its subscription; the watcher reports real removal.
		if prior := w.watchID[req.WatchID]; prior != nil && prior.subs[req.WatchID].path != req.Root+"\x00"+req.RelPath {
			w.removeSubscriptionLocked(req.WatchID)
		}
		w.mu.Unlock()
		return
	}
	if prior := w.watchID[req.WatchID]; prior != nil && prior.abs != abs {
		w.removeSubscriptionLocked(req.WatchID)
	}
	now := time.Now()
	dir := w.dirs[abs]
	start := dir == nil
	var dropped *wire.FileTreeDelta
	if start {
		if len(w.dirs) >= w.max {
			var oldest *watchedTreeDir
			for _, candidate := range w.dirs {
				if oldest == nil || candidate.lastRenew.Before(oldest.lastRenew) {
					oldest = candidate
				}
			}
			if oldest != nil {
				dropped = w.dropLocked(oldest)
			}
		}
		dir = &watchedTreeDir{request: req, abs: abs, entries: entries, version: version,
			subs: make(map[string]treeSubscription), done: make(chan struct{})}
		w.dirs[abs] = dir
	}
	dir.lastRenew = now
	dir.subs[req.WatchID] = treeSubscription{until: now.Add(fileTreeWatchLease), path: req.Root + "\x00" + req.RelPath}
	w.watchID[req.WatchID] = dir
	w.mu.Unlock()
	if dropped != nil {
		w.emit(*dropped)
	}
	if start {
		go w.run(dir)
	}
}

func (w *treeWatcher) unwatch(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.pending, id)
	w.removeSubscriptionLocked(id)
}

func (w *treeWatcher) removeSubscriptionLocked(id string) {
	dir := w.watchID[id]
	if dir == nil {
		return
	}
	delete(dir.subs, id)
	delete(w.watchID, id)
	if len(dir.subs) == 0 {
		delete(w.dirs, dir.abs)
		close(dir.done)
	}
}

func (w *treeWatcher) closeAll() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	for id := range w.watchID {
		w.removeSubscriptionLocked(id)
	}
	clear(w.pending)
}

func (w *treeWatcher) dropLocked(dir *watchedTreeDir) *wire.FileTreeDelta {
	if len(dir.subs) == 0 {
		return nil
	}
	for id := range dir.subs {
		w.removeSubscriptionLocked(id)
	}
	delta := treePathDelta(dir.request, wire.FileTreeDelta{Dropped: true,
		BaseVersion: dir.version, Version: dir.version, Added: []wire.FileEntry{}, Changed: []wire.FileEntry{}, Removed: []string{}})
	return &delta
}

func (w *treeWatcher) drop(dir *watchedTreeDir) {
	w.mu.Lock()
	delta := w.dropLocked(dir)
	w.mu.Unlock()
	if delta != nil {
		w.emit(*delta)
	}
}

type resolvedTree struct {
	response wire.FileTreeResponse
	abs      string
}

var readFileTreeGuarded = guardedHandler(fsRequestHardCap, func(req wire.FileTreeRequest) resolvedTree {
	resp, abs := readFileTree(req, guardedFS{inner: osFS{}, opTimeout: browseOpTimeout})
	return resolvedTree{response: resp, abs: abs}
}, func(req wire.FileTreeRequest) resolvedTree {
	return resolvedTree{response: fileTreeTimeoutResp(req)}
})

func (w *treeWatcher) run(dir *watchedTreeDir) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		w.drop(dir)
		return
	}
	defer closeCompletionWatcher(watcher)
	if err := watcher.Add(dir.abs); err != nil {
		w.drop(dir)
		return
	}
	// Catch changes between the first listing and registration with fsnotify.
	batch := time.NewTimer(fileTreeWatchBatch)
	defer batch.Stop()
	pending := true
	// poll-ok: expire subscriptions that never sent an explicit unwatch.
	leases := time.NewTicker(time.Second)
	defer leases.Stop()
	for {
		select {
		case <-dir.done:
			return
		case now := <-leases.C:
			w.mu.Lock()
			for id, sub := range dir.subs {
				if !now.Before(sub.until) {
					w.removeSubscriptionLocked(id)
				}
			}
			w.mu.Unlock()
		case event, ok := <-watcher.Events:
			if !ok || event.Name == dir.abs && event.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
				w.drop(dir)
				return
			}
			if !pending {
				batch.Reset(fileTreeWatchBatch)
				pending = true
			}
		case <-watcher.Errors:
			w.drop(dir)
			return
		case <-batch.C:
			pending = false
			result := readFileTreeGuarded(dir.request)
			if result.response.Error != "" || result.abs != dir.abs {
				w.drop(dir)
				return
			}
			w.refresh(dir, result.response)
		}
	}
}

func (w *treeWatcher) refresh(dir *watchedTreeDir, result wire.FileTreeResponse) {
	if result.Version == dir.version {
		return
	}
	delta := treeDelta(dir.entries, result.Entries)
	delta.BaseVersion, delta.Version = dir.version, result.Version
	w.mu.Lock()
	dir.entries, dir.version = result.Entries, result.Version
	active := len(dir.subs) != 0
	w.mu.Unlock()
	if active {
		w.emit(treePathDelta(dir.request, delta))
	}
}

func treePathDelta(req wire.FileTreeRequest, d wire.FileTreeDelta) wire.FileTreeDelta {
	d.MachineID, d.Root, d.RelPath = req.MachineID, req.Root, req.RelPath
	return d
}

func treeDelta(previous, current []wire.FileEntry) wire.FileTreeDelta {
	d := wire.FileTreeDelta{Added: []wire.FileEntry{}, Changed: []wire.FileEntry{}, Removed: []string{}}
	old := make(map[string]wire.FileEntry, len(previous))
	for _, entry := range previous {
		old[entry.Name] = entry
	}
	for _, entry := range current {
		if before, found := old[entry.Name]; !found {
			d.Added = append(d.Added, entry)
		} else if entry != before {
			d.Changed = append(d.Changed, entry)
		}
		delete(old, entry.Name)
	}
	for name := range old {
		d.Removed = append(d.Removed, name)
	}
	slices.Sort(d.Removed)
	return d
}

// startFileTrees gives one relay connection its directory watcher; deltas and
// watched responses share the connection's send queue and are dropped when it
// is full or closed.
func (l *RelayLink) startFileTrees(ch chan linkItem, queuedConv *atomic.Int64, done chan struct{}) *treeWatcher {
	send := func(frame wire.Frame) {
		select {
		case ch <- linkItem{Frame: frame, enqueuedAt: l.queueClock(), convAhead: queuedConv.Load()}:
		case <-done:
		default:
		}
	}
	trees := newTreeWatcher(fileTreeWatchMax, func(delta wire.FileTreeDelta) {
		if frame, err := wire.NewFrame(wire.TypeFileTreeDelta, delta); err == nil {
			send(frame)
		}
	})
	trees.send = send
	l.fileTrees.Store(trees)
	return trees
}

// watchFileTree answers a watching listing request and subscribes to the
// directory. It reports false when the request is a plain listing.
func (l *RelayLink) watchFileTree(cmd wire.FileTreeRequest) bool {
	trees := l.fileTrees.Load()
	if !cmd.Watch || cmd.WatchID == "" || trees == nil {
		return false
	}
	ticket := trees.begin(cmd.WatchID)
	go func() {
		result := readFileTreeGuarded(cmd)
		resp := result.response
		if resp.Error == "" && cmd.Known != "" && cmd.Known == resp.Version {
			resp.Unchanged, resp.Entries = true, []wire.FileEntry{}
		}
		if frame, err := wire.NewFrame(wire.TypeFileTreeResponse, resp); err == nil {
			trees.send(frame)
		}
		trees.watch(cmd, result.abs, result.response.Entries, result.response.Version, ticket)
	}()
	return true
}

func (l *RelayLink) unwatchFileTree(f wire.Frame) {
	var cmd wire.FileTreeUnwatch
	if trees := l.fileTrees.Load(); trees != nil && f.Decode(&cmd) == nil {
		trees.unwatch(cmd.WatchID)
	}
}
