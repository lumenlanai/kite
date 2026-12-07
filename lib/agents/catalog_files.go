package agents

import _ "embed"

// 编进发布产物的锁定记录与依赖树锁定。
//
// Go 的 embed 只认静态路径，所以新增一家要在这里加两行（archive 一行 / npm_tree 两行），
// 再在 catalog.json 里收录。两处都改了才算真的收录——catalog 找不到这里的条目会直接报错，
// 不会静默跳过（静默跳过等于把这家从安装表里悄悄删掉）。

//go:embed codex.json
var codexRaw []byte

//go:embed opencode.json
var opencodeRaw []byte

//go:embed claude-code.json
var claudeCodeRaw []byte

//go:embed copilot.json
var copilotRaw []byte

//go:embed qoder.json
var qoderRaw []byte

//go:embed kimi.json
var kimiRaw []byte

//go:embed copilot.package.json
var copilotPackageJSON []byte

//go:embed copilot.package-lock.json
var copilotLockfile []byte

//go:embed qoder.package.json
var qoderPackageJSON []byte

//go:embed qoder.package-lock.json
var qoderLockfile []byte

// vendorLocks 是每家锁定记录的原始字节，键是归一化厂商串。
var vendorLocks = map[string][]byte{
	"claude-code": claudeCodeRaw,
	"codex":       codexRaw,
	"opencode":    opencodeRaw,
	"copilot":     copilotRaw,
	"qoder":       qoderRaw,
	"kimi":        kimiRaw,
	SelfVendor:    dshRaw,
}

// npmTree 是 npm_tree 家的依赖树锁定（package.json + package-lock.json）。
type npmTree struct {
	Manifest []byte
	Lockfile []byte
}

// npmTrees 只放 npm_tree 家；archive 家不进这张表。
// DSH 的历史记录也带着一份依赖树锁定（旧 npm ci 路径的产物），保留校验，但运行时不使用。
var npmTrees = map[string]npmTree{
	"copilot":  {Manifest: copilotPackageJSON, Lockfile: copilotLockfile},
	"qoder":    {Manifest: qoderPackageJSON, Lockfile: qoderLockfile},
	SelfVendor: {Manifest: dshPackageJSON, Lockfile: dshLockfile},
}
