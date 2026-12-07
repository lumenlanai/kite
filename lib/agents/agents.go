// Package agents 把云鸢自管安装的第三方智能体的锁定版本嵌进发布产物。
//
// 锁定文件是发布产物，不是运行时配置：daemon 装什么版本、校验什么摘要都由它决定，
// 用户机器上的环境变量改不了这两件事。改它之前，新版本必须先过真机门
// （gateRun / candidateSha / verifiedAt 三项同时填上才算过）。
package agents

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/mod/semver"
)

//go:embed dsh.json
var dshRaw []byte

// 依赖树的锁定：package.json 只声明主包，lockfile 把整棵依赖树（每个包的下载地址与 sha512）钉死。
// 安装用 `npm ci` 按它还原——npm 会逐个核对摘要，任何一个包被调包都装不上。
// 重新生成：在空目录放好 dsh.package.json（存成 package.json），
// 跑 `npm install --package-lock-only --ignore-scripts`，把得到的 package-lock.json 存成 dsh.package-lock.json。
//
//go:embed dsh.package.json
var dshPackageJSON []byte

//go:embed dsh.package-lock.json
var dshLockfile []byte

// Lock 是一家自管安装智能体的锁定记录。
type Lock struct {
	// Vendor / Display / License / LicenseBasis 来自 catalog.json，不写在各家的锁定文件里。
	Vendor       string `json:"-"`
	Display      string `json:"-"`
	License      string `json:"-"`
	LicenseBasis string `json:"-"`

	// Kind 是安装方式：archive（默认）/ npm_tree。空 = archive（历史 DSH 记录没写这一项）。
	Kind string `json:"kind,omitempty"`
	// SourceKind 是下载源类型：mirror（默认）/ upstream。空 = mirror。
	SourceKind string `json:"sourceKind,omitempty"`
	// Hosts 是 upstream 允许的主机（含重定向目标）；mirror 不用。
	Hosts []string `json:"hosts,omitempty"`
	// Runtime 非空表示入口要用云鸢自带的 Node 跑（目前只有 DSH = node）。
	Runtime string `json:"runtime,omitempty"`
	// Entry 是解包后入口的相对路径（按平台）。archive 与 npm_tree 都用它。
	Entry map[string]string `json:"entry,omitempty"`
	// UnpackedBytes 是 npm_tree 解包后占用的字节数（按平台，来自各包 registry 的 unpackedSize 之和）。
	// npm_tree 没有单一归档，磁盘预算只能按这份登记算；archive 用归档大小推算。
	UnpackedBytes map[string]int64 `json:"unpackedBytes,omitempty"`
	// Archive 是 generic archive 的下载物（按平台）；DSH 用 node + bundle，不写这一项。
	Archive map[string]Artifact `json:"archive,omitempty"`
	// Origin 是 mirror 家官方发布物的原始地址（https://github.com/<官方仓>/releases/download/<tag>/，
	// 以 / 结尾，文件名同 Archive[*].File）。只给 CI 搬运用：agents-runtime-publish 从这里原字节下载、
	// 按本条 sha256 / size 核对后传到 Source 指向的不可变 CDN 路径。daemon 不读它，安装永远只走 Source。
	Origin string `json:"origin,omitempty"`
	// SelfCheck 是装好后试运行的参数；空 = ["--version"]。
	SelfCheck []string `json:"selfCheck,omitempty"`
	// VersionPattern 从试运行输出里取版本的正则（第 1 个捕获组）；空 = 取首行第一个 x.y.z。
	VersionPattern string `json:"versionPattern,omitempty"`

	// Package 是 npm 包名。
	Package string `json:"package"`
	// Version 是锁定版本；daemon 只装这一版。
	Version string `json:"version"`
	// Integrity 是该版本主包 tarball 的 npm integrity（sha512-<base64>），安装时逐字节核对。
	Integrity string `json:"integrity"`
	// MinVersion 是仍可继续使用的最低版本：新版本没装上时，旧的受管前缀只有不低于它才会被沿用。
	MinVersion  string                   `json:"minVersion"`
	Node        NodeLock                 `json:"node"`
	Bundle      BundleLock               `json:"bundle"`
	BundleIndex map[string]IndexArtifact `json:"bundleIndex,omitempty"`
	Gates       map[string]Gate          `json:"gates"`
	Patches     []Patch                  `json:"patches,omitempty"`
	Source      string                   `json:"source"`

	// PackageJSON / Lockfile 是依赖树锁定（见上），随发布产物内嵌，不来自 dsh.json。
	PackageJSON []byte `json:"-"`
	Lockfile    []byte `json:"-"`
	// Digest is computed from the paired fields for runtime pair records.
	Digest string `json:"-"`
}

// Patch records a reviewed source change applied after npm integrity verification.
type Patch struct {
	File        string `json:"file"`
	SHA256      string `json:"sha256"`
	EntrySHA256 string `json:"entrySha256"`
	Purpose     string `json:"purpose"`
}

// Artifact is an immutable downloadable archive, relative to the compiled Source.
type Artifact struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// IndexArtifact describes an immutable platform-specific bundle index.
type IndexArtifact struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type NodeLock struct {
	Version   string              `json:"version"`
	Platforms map[string]Artifact `json:"platforms"`
}
type BundleArtifact struct {
	Artifact
	UnpackedSize   int64  `json:"unpackedSize"`
	Files          int    `json:"files"`
	MaxRelPath     int    `json:"maxRelPath"`
	ManifestSHA256 string `json:"manifestSha256"`
}
type BundleLock struct {
	Revision  int                       `json:"revision"`
	Platforms map[string]BundleArtifact `json:"platforms"`
}
type Gate struct {
	PairID       string `json:"pairId"`
	GateRun      string `json:"gateRun"`
	CandidateSHA string `json:"candidateSha"`
	VerifiedAt   string `json:"verifiedAt"`
}

// TreePackage is one platform-applicable package from the locked npm tree.
type TreePackage struct{ Path, Resolved, Integrity string }

// TreePackages uses the same os/cpu/libc filters as dshbundle applicable().
func (l Lock) TreePackages(platform string) []TreePackage {
	platforms := map[string][2]string{"linux-x64": {"linux", "x64"}, "linux-arm64": {"linux", "arm64"}, "darwin-x64": {"darwin", "x64"}, "darwin-arm64": {"darwin", "arm64"}, "win-x64": {"win32", "x64"}}
	spec, ok := platforms[platform]
	if !ok {
		return nil
	}
	var tree struct {
		Packages map[string]struct {
			Resolved             string            `json:"resolved"`
			Integrity            string            `json:"integrity"`
			OS                   []string          `json:"os"`
			CPU                  []string          `json:"cpu"`
			Libc                 []string          `json:"libc"`
			Optional             bool              `json:"optional"`
			Dependencies         map[string]string `json:"dependencies"`
			OptionalDependencies map[string]string `json:"optionalDependencies"`
			PeerDependencies     map[string]string `json:"peerDependencies"`
			PeerDependenciesMeta map[string]struct {
				Optional bool `json:"optional"`
			} `json:"peerDependenciesMeta"`
		} `json:"packages"`
	}
	if json.Unmarshal(l.Lockfile, &tree) != nil {
		return nil
	}
	permits := func(values []string, target string) bool {
		if len(values) == 0 {
			return true
		}
		positive, matched := false, false
		for _, value := range values {
			if value == "!"+target {
				return false
			}
			if !strings.HasPrefix(value, "!") {
				positive = true
				if value == target || value == "any" {
					matched = true
				}
			}
		}
		return !positive || matched
	}
	if _, ok := tree.Packages[""]; !ok {
		return nil
	}
	found := map[string]bool{}
	pending := []string{""}
	for len(pending) > 0 {
		parent := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		pkg := tree.Packages[parent]
		deps := map[string]bool{}
		for name := range pkg.Dependencies {
			deps[name] = false
		}
		for name := range pkg.OptionalDependencies {
			deps[name] = true
		}
		for name := range pkg.PeerDependencies {
			if _, ok := deps[name]; !ok {
				deps[name] = pkg.PeerDependenciesMeta[name].Optional
			}
		}
		for name, optional := range deps {
			prefix := parent
			candidate := ""
			for {
				if prefix == "" {
					candidate = "node_modules/" + name
				} else {
					candidate = prefix + "/node_modules/" + name
				}
				if _, ok := tree.Packages[candidate]; ok {
					break
				}
				if prefix == "" {
					candidate = ""
					break
				}
				if idx := strings.LastIndex(prefix, "/node_modules/"); idx >= 0 {
					prefix = prefix[:idx]
				} else {
					prefix = ""
				}
			}
			if candidate == "" {
				if optional {
					continue
				}
				return nil
			}
			child := tree.Packages[candidate]
			if !permits(child.OS, spec[0]) || !permits(child.CPU, spec[1]) || (spec[0] == "linux" && !permits(child.Libc, "glibc")) {
				if !optional && !child.Optional {
					return nil
				}
				continue
			}
			if !found[candidate] {
				found[candidate] = true
				pending = append(pending, candidate)
			}
		}
	}
	var result []TreePackage
	for name := range found {
		pkg := tree.Packages[name]
		result = append(result, TreePackage{Path: name, Resolved: pkg.Resolved, Integrity: pkg.Integrity})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Path < result[j].Path })
	return result
}

// PairID is independent of generation, source and evidence.
func (l Lock) PairID(platform string) string {
	n, nok := l.Node.Platforms[platform]
	b, bok := l.Bundle.Platforms[platform]
	if !nok || !bok {
		return ""
	}
	sum := sha256.Sum256([]byte(n.SHA256 + b.SHA256))
	return hex.EncodeToString(sum[:])[:16]
}

// Verified checks only the named platform and the current pair.
func (l Lock) Verified(platform string) bool {
	g, ok := l.Gates[platform]
	return ok && l.PairID(platform) != "" && g.PairID == l.PairID(platform) && g.GateRun != "" && g.CandidateSHA != "" && g.VerifiedAt != ""
}

// LockDigest covers the immutable pair, excluding source, minVersion and gates.
func (l Lock) LockDigest() string {
	raw, _ := json.Marshal(struct {
		Package   string     `json:"package"`
		Version   string     `json:"version"`
		Integrity string     `json:"integrity"`
		Node      NodeLock   `json:"node"`
		Bundle    BundleLock `json:"bundle"`
	}{l.Package, l.Version, l.Integrity, l.Node, l.Bundle})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (l Lock) NodePath(platform string) string {
	return "node/v" + l.Node.Version + "/" + l.Node.Platforms[platform].File
}
func (l Lock) BundlePath(platform string) string {
	return fmt.Sprintf("dsh/%s/r%d/%s", l.Version, l.Bundle.Revision, l.Bundle.Platforms[platform].File)
}

var fullVersion = regexp.MustCompile(`^[0-9]+[.][0-9]+[.][0-9]+(?:-[0-9A-Za-z.-]+)?(?:[+][0-9A-Za-z.-]+)?$`)
var sha256Hex = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

func validVersion(s string) bool { return fullVersion.MatchString(s) && semver.IsValid("v"+s) }

// Validate rejects incomplete metadata before the daemon can attempt a download.
func (l Lock) Validate() error {
	switch l.KindName() {
	case KindArchive:
		if l.dshShaped() {
			return l.validateDSH()
		}
		return l.validateArchive()
	case KindNPMTree:
		return l.validateNPMTree()
	default:
		return fmt.Errorf("agents lock: unknown kind %q", l.Kind)
	}
}

// DSH 返回嵌进发布产物的 DeepSeek Harness 锁定记录（Lookup 的薄包装，保留给既有调用点）。
func DSH() (Lock, error) {
	l, ok := Lookup(SelfVendor)
	if !ok {
		list, err := Catalog()
		if err != nil {
			return Lock{}, err
		}
		return Lock{}, fmt.Errorf("agents lock: 安装表里没有 %s（共 %d 家）", SelfVendor, len(list))
	}
	return l, nil
}

// SelfVendor 是 DeepSeek Harness 的归一化厂商串。
const SelfVendor = "deepseek-harness"

// npmRegistryHost 是 npm 官方 registry 的主机。
const npmRegistryHost = "registry.npmjs.org"

// TreeHosts 返回依赖树里每个包的下载地址允许落在哪些主机上：npm_tree / upstream 用本条登记的 Hosts；
// DSH 的那棵树是旧 npm ci 路径的生成物（dsh.json 由 tools/dshbundle 生成、逐字节比对，不手加字段），
// 它的 Source 是云鸢 CDN，树里的包只许来自 npm 官方 registry。其余记录没有依赖树，返回空。
func (l Lock) TreeHosts() []string {
	if len(l.Hosts) > 0 {
		return l.Hosts
	}
	if l.dshShaped() {
		return []string{npmRegistryHost}
	}
	return nil
}

// dshShaped 报告这条记录是不是 DSH 的 node + bundle 形态（与 Validate 的分支口径一致）。
func (l Lock) dshShaped() bool {
	return l.Runtime == RuntimeNode || l.Node.Version != "" || l.Bundle.Revision > 0
}

// ValidateTree 校验依赖树锁定与锁定记录自洽：主包的版本与摘要和记录一致；
// 树里每一个包都带 sha512 摘要（没有摘要的包 npm ci 不会替我们核对），
// 下载地址是 https、主机在 TreeHosts 之内、不带用户信息 / query / fragment，
// 树路径只由 node_modules/<包名> 逐层组成（拒绝上跳、绝对路径与 link 包）。
func (l Lock) ValidateTree() error {
	var tree struct {
		LockfileVersion int `json:"lockfileVersion"`
		Packages        map[string]struct {
			Version   string `json:"version"`
			Resolved  string `json:"resolved"`
			Integrity string `json:"integrity"`
			Link      bool   `json:"link"`
		} `json:"packages"`
	}
	if err := json.Unmarshal(l.Lockfile, &tree); err != nil {
		return fmt.Errorf("agents lock: 依赖树锁定文件解析失败: %w", err)
	}
	if tree.LockfileVersion < 2 {
		return fmt.Errorf("agents lock: 依赖树锁定文件版本 %d 太旧，需要 npm 7 以上生成的格式", tree.LockfileVersion)
	}
	var manifest struct {
		Dependencies map[string]string `json:"dependencies"`
	}
	if err := json.Unmarshal(l.PackageJSON, &manifest); err != nil {
		return fmt.Errorf("agents lock: package.json 解析失败: %w", err)
	}
	if got := manifest.Dependencies[l.Package]; got != l.Version {
		return fmt.Errorf("agents lock: package.json 里 %s 的版本是 %q，锁定版本是 %q", l.Package, got, l.Version)
	}
	main, ok := tree.Packages["node_modules/"+l.Package]
	if !ok {
		return fmt.Errorf("agents lock: 依赖树锁定文件里没有主包 %s", l.Package)
	}
	if main.Version != l.Version || main.Integrity != l.Integrity {
		return fmt.Errorf("agents lock: 依赖树里主包的版本 / 摘要与锁定记录不一致")
	}
	hosts := l.TreeHosts()
	if len(hosts) == 0 {
		return fmt.Errorf("agents lock: 依赖树没有登记允许的下载主机")
	}
	for path, pkg := range tree.Packages {
		if path == "" {
			continue
		}
		if !validTreePath(path) {
			return fmt.Errorf("agents lock: 依赖树路径 %q 不合法", path)
		}
		if pkg.Link || !strings.HasPrefix(pkg.Integrity, "sha512-") {
			return fmt.Errorf("agents lock: 依赖树里的 %s 是 link 包或没有 sha512 摘要", path)
		}
		if err := treeResolvedAllowed(pkg.Resolved, hosts); err != nil {
			return fmt.Errorf("agents lock: 依赖树里的 %s: %w", path, err)
		}
	}
	return nil
}

// treeResolvedAllowed 核一个包的下载地址：https、主机（含端口）逐字落在登记表里、无用户信息与 query / fragment。
func treeResolvedAllowed(raw string, hosts []string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Opaque != "" {
		return fmt.Errorf("下载地址不是 https: %q", raw)
	}
	if u.User != nil {
		return fmt.Errorf("下载地址带用户信息")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return fmt.Errorf("下载地址带 query 或 fragment: %q", raw)
	}
	for _, h := range hosts {
		if strings.EqualFold(u.Host, strings.TrimSpace(h)) {
			return nil
		}
	}
	return fmt.Errorf("下载主机 %q 不在登记表 %v 里", u.Host, hosts)
}

var (
	treeNameSegment  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	treeScopeSegment = regexp.MustCompile(`^@[a-z0-9][a-z0-9._-]*$`)
)

// validTreePath 只认 node_modules/<名>[/node_modules/<名>...]，名可以是 @scope/name。
func validTreePath(path string) bool {
	parts := strings.Split(path, "/")
	for i := 0; i < len(parts); {
		if parts[i] != "node_modules" || i+1 >= len(parts) {
			return false
		}
		i++
		if strings.HasPrefix(parts[i], "@") {
			if !treeScopeSegment.MatchString(parts[i]) || i+1 >= len(parts) || !treeNameSegment.MatchString(parts[i+1]) {
				return false
			}
			i += 2
			continue
		}
		if !treeNameSegment.MatchString(parts[i]) {
			return false
		}
		i++
	}
	return len(parts) > 0
}

func parse(raw []byte) (Lock, error) {
	var l Lock
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&l); err != nil {
		return Lock{}, fmt.Errorf("agents lock: 解析失败: %w", err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return Lock{}, fmt.Errorf("agents lock: trailing JSON")
	}
	if err := l.Validate(); err != nil {
		return Lock{}, err
	}
	return l, nil
}
