package daemon

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func TestFileTreeVersionUnchangedAndWatch(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a", "b", "c"} {
		if err := os.Mkdir(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	deltas := make(chan wire.FileTreeDelta, 16)
	w := newTreeWatcher(2, func(d wire.FileTreeDelta) { deltas <- d })
	t.Cleanup(w.closeAll)
	watch := func(dir, id string) string {
		t.Helper()
		req := wire.FileTreeRequest{MachineID: "m-tree", Root: root, RelPath: dir, WatchID: id, Watch: true}
		first := handleFileTree(req)
		if first.Error != "" || first.Version == "" {
			t.Fatalf("list %s: %+v", dir, first)
		}
		req.Known = first.Version
		if cached := handleFileTree(req); !cached.Unchanged || len(cached.Entries) != 0 || cached.Version != first.Version {
			t.Fatalf("unchanged list: %+v", cached)
		}
		result := readFileTreeGuarded(req)
		w.watch(req, result.abs, first.Entries, first.Version, w.begin(id))
		return first.Version
	}
	write := func(dir, name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, dir, name), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(dir, name, base string, dropped bool) string {
		t.Helper()
		select {
		case d := <-deltas:
			if d.MachineID != "m-tree" || d.Root != root || d.RelPath != dir || d.Dropped != dropped || (base != "" && d.BaseVersion != base) {
				t.Fatalf("unexpected delta: %+v", d)
			}
			if name != "" && (len(d.Added) != 1 || d.Added[0].Name != name) {
				t.Fatalf("delta did not add %s: %+v", name, d)
			}
			return d.Version
		case <-time.After(time.Second):
			t.Fatalf("no file tree delta for %s", dir)
			return ""
		}
	}
	noDelta := func() {
		t.Helper()
		select {
		case d := <-deltas:
			t.Fatalf("unexpected delta after unwatch: %+v", d)
		case <-time.After(time.Second):
		}
	}
	base := watch("a/.", "w1")
	write("a", "first")
	base = expect("a/.", "first", base, false)
	watch("a", "w2")
	w.unwatch("w1")
	write("a", "second")
	expect("a/.", "second", base, false)
	w.unwatch("w2")
	write("a", "third")
	noDelta()
	watch("a", "w3")
	baseB := watch("b", "w4")
	baseC := watch("c", "w5")
	expect("a", "", "", true)
	write("a", "evicted")
	noDelta()
	write("b", "kept-b")
	expect("b", "kept-b", baseB, false)
	write("c", "kept-c")
	expect("c", "kept-c", baseC, false)
}
