package wire

type permissionRank struct {
	rank     int
	reviewed bool
}

var permissionRanks = map[string]map[string]permissionRank{
	"claude-code": {
		"plan": {1, false}, "dontAsk": {1, false},
		"manual": {2, true}, "attended": {2, true}, "default": {2, false},
		"acceptEdits":       {3, true},
		"auto":              {4, true},
		"bypassPermissions": {5, false},
	},
	"codex": {
		"readOnly": {1, false}, "plan": {1, false},
		"manual": {2, true}, "attended": {2, true},
		"auto":       {3, true},
		"fullAccess": {4, false}, "yolo": {4, false},
	},
	"deepseek-harness": {
		"readOnly": {1, false}, "auto": {2, false}, "fullAccess": {3, false},
	},
	"antigravity": {"attended": {2, true}, "default": {2, true}},
	"grok":        {"attended": {2, true}, "default": {2, true}},
}

var permissionDefaultReferences = map[string]string{
	"claude-code":      "auto",
	"codex":            "auto",
	"deepseek-harness": "auto",
	"antigravity":      "default",
	"grok":             "default",
}

// PermissionModeDefaultReference is the rank reference for an unset or native default.
func PermissionModeDefaultReference(vendor string) string {
	return permissionDefaultReferences[VendorOf(vendor)]
}

// PermissionModeRank reports a reviewed ordering for comparing permission width.
// Larger values represent wider permissions.
func PermissionModeRank(vendor, mode string) (int, bool) {
	entry, exists := permissionRanks[VendorOf(vendor)][mode]
	return entry.rank, exists
}

func PermissionModeNoWider(vendor, mode, ref string) bool {
	rank, known := PermissionModeRank(vendor, mode)
	refRank, refKnown := PermissionModeRank(vendor, ref)
	return known && refKnown && rank <= refRank
}

func PermissionModeReviewed(vendor, mode string) bool {
	return permissionRanks[VendorOf(vendor)][mode].reviewed
}
