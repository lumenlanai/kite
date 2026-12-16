package wire

// CapFileTreeWatch enables conditional file tree requests and directory watches.
const CapFileTreeWatch = "file-tree-watch"

// LegacyDataGuardPrefilter denotes guard entries that still use the legacy prefilter.
const LegacyDataGuardPrefilter = "guard.legacy-prefilter"

// FileTreeDelta carries changes to a watched directory from daemon to relay to web.
// It has no watch ID: the daemon watches each directory once and every
// subscription of that directory shares the delta. Root and RelPath repeat the
// first subscriber's request so the web can match them literally.
type FileTreeDelta struct {
	MachineID   string      `json:"machineId"`
	Root        string      `json:"root"`
	RelPath     string      `json:"relPath"`
	BaseVersion string      `json:"baseVersion"`
	Version     string      `json:"version"`
	Added       []FileEntry `json:"added"`
	Changed     []FileEntry `json:"changed"`
	Removed     []string    `json:"removed"`
	Dropped     bool        `json:"dropped"`
}

// FileTreeUnwatch releases a web subscription on the daemon. web→relay→daemon,
// with no reply.
type FileTreeUnwatch struct {
	MachineID string `json:"machineId"`
	Root      string `json:"root"`
	RelPath   string `json:"relPath"`
	WatchID   string `json:"watchId"`
}
