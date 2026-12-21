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
	"antigravity": {
		"plan": {1, false}, "attended": {2, true}, "default": {2, true},
		"accept-edits": {3, false}, "auto": {4, false}, "bypassPermissions": {5, false},
	},
	"grok": {
		"attended": {2, true}, "default": {2, true}, "auto": {3, false}, "yolo": {4, false},
	},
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

// permissionAllowAll 只列「本来就不逐条问」的档：托管观察靠它判断过哪道门。
// 其余一切（只读、计划、逐次询问、auto、未知档、切档中）都走远程终端那道门。
var permissionAllowAll = map[string]map[string]bool{
	"claude-code":      {"bypassPermissions": true},
	"codex":            {"fullAccess": true, "yolo": true},
	"deepseek-harness": {"fullAccess": true},
	"antigravity":      {"bypassPermissions": true},
	"grok":             {"yolo": true},
}

// PermissionModeAllowAll 报告这一档是否是「全部放行」。OpenCode 等不在档位表里的一律返回 false。
func PermissionModeAllowAll(vendor, mode string) bool {
	return permissionAllowAll[VendorOf(vendor)][mode]
}
