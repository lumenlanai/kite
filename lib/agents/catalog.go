package agents

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"golang.org/x/mod/semver"
)

const mirrorSourcePrefix = "mirror:"

var ErrRuntimeMirrorUnconfigured = errors.New("runtime_mirror_unconfigured")

// SourceURL resolves a catalog source against the deployment's runtime mirror.
func (l Lock) SourceURL(mirror string) (string, error) {
	path, mirrored := strings.CutPrefix(l.Source, mirrorSourcePrefix)
	if !mirrored {
		return l.Source, nil
	}
	if mirror == "" {
		return "", ErrRuntimeMirrorUnconfigured
	}
	return mirror + path, nil
}

// 安装表（catalog）是「云鸢替用户装哪几家、每家怎么装」的唯一清单。
//
// catalog.json 只列收录哪几家、展示顺序与许可证依据；每一家的锁定记录在 catalog_files.go 里
// 按厂商串编进产物（DSH 沿用 dsh.json 的历史文件名）。两张表都是发布产物：
// daemon 装什么版本、从哪下、校验什么摘要由它们决定，用户机器上的环境变量改不了。
//
// 收录新的一家之前，许可证与官方发布物必须逐家核实过（license / licenseBasis 必填）；
// 核不实的家不进表——「先放进去回头再说」等于把没有依据的下载源发给所有用户。

const (
	// KindArchive：每个平台一个归档文件（tar.gz / zip / 单个可执行文件），记 sha256、size、
	// 解包后的入口相对路径；runtime=node 表示入口要用云鸢自带的 Node 跑（DSH）。
	KindArchive = "archive"
	// KindNPMTree：package.json + package-lock.json，由云鸢自带 Node 的 npm 执行 npm ci，
	// npm 逐包核对 sha512。
	KindNPMTree = "npm_tree"

	// SourceMirror：许可证允许再分发，CI 把官方发布物原样搬到云鸢 CDN，daemon 从 CDN 取。
	SourceMirror = "mirror"
	// SourceUpstream：许可证不允许再分发，daemon 从官方源取；主机按家登记在 Hosts 里。
	SourceUpstream = "upstream"

	// RuntimeNode：入口要用云鸢自带 Node 跑。
	RuntimeNode = "node"
)

//go:embed catalog.json
var catalogRaw []byte

// catalogFile 是一条收录记录。
type catalogFile struct {
	// Vendor 是归一化厂商串（与 wire.VendorOf 的结果一致）。
	Vendor string `json:"vendor"`
	// Display 是界面展示名。
	Display string `json:"display"`
	// License 是 SPDX 标识；LicenseBasis 是核实依据（官方许可证页 / 仓库 LICENSE）。
	License      string `json:"license"`
	LicenseBasis string `json:"licenseBasis"`
}

type catalogDoc struct {
	Agents []catalogFile `json:"agents"`
}

func loadCatalog() ([]Lock, error) {
	var doc catalogDoc
	dec := json.NewDecoder(strings.NewReader(string(catalogRaw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("agents catalog: 解析失败: %w", err)
	}
	if len(doc.Agents) == 0 {
		return nil, fmt.Errorf("agents catalog: 安装表不能为空")
	}
	seen := map[string]bool{}
	out := make([]Lock, 0, len(doc.Agents))
	for _, entry := range doc.Agents {
		vendor := strings.TrimSpace(entry.Vendor)
		if vendor == "" || seen[vendor] {
			return nil, fmt.Errorf("agents catalog: vendor 为空或重复: %q", entry.Vendor)
		}
		seen[vendor] = true
		if strings.TrimSpace(entry.Display) == "" || strings.TrimSpace(entry.License) == "" || strings.TrimSpace(entry.LicenseBasis) == "" {
			return nil, fmt.Errorf("agents catalog: %s 缺少 display / license / licenseBasis", vendor)
		}
		raw, ok := vendorLocks[vendor]
		if !ok {
			return nil, fmt.Errorf("agents catalog: %s 的锁定记录没有编进产物（catalog_files.go）", vendor)
		}
		lock, err := parse(raw)
		if err != nil {
			return nil, fmt.Errorf("agents catalog: %s: %w", vendor, err)
		}
		if err := validateMirrorVendor(vendor, lock); err != nil {
			return nil, err
		}
		lock.Vendor = vendor
		lock.Display = entry.Display
		lock.License = entry.License
		lock.LicenseBasis = entry.LicenseBasis
		// 依赖树锁定对 npm_tree 是必需项；DSH 的历史记录也带着它（旧 npm ci 路径的产物），
		// 保留着继续校验：它不是运行时要用的东西，但「发布产物里这份锁是自洽的」仍要有守门。
		if tree, ok := npmTrees[vendor]; ok {
			if lock.KindName() == KindNPMTree && (len(tree.Manifest) == 0 || len(tree.Lockfile) == 0) {
				return nil, fmt.Errorf("agents catalog: %s 是 npm_tree，但依赖树锁定没有编进产物", vendor)
			}
			lock.PackageJSON, lock.Lockfile = tree.Manifest, tree.Lockfile
			if err := lock.ValidateTree(); err != nil {
				return nil, fmt.Errorf("agents catalog: %s: %w", vendor, err)
			}
		} else if lock.KindName() == KindNPMTree {
			return nil, fmt.Errorf("agents catalog: %s 是 npm_tree，但依赖树锁定没有编进产物", vendor)
		}
		lock.Digest = lock.LockDigest()
		out = append(out, lock)
	}
	return out, nil
}

var catalogOnce = sync.OnceValues(loadCatalog)

// Catalog 返回编译进发布产物的安装表，顺序即界面展示顺序。
func Catalog() ([]Lock, error) { return catalogOnce() }

// Lookup 按归一化厂商串取一条锁定记录。
func Lookup(vendor string) (Lock, bool) {
	list, err := Catalog()
	if err != nil {
		return Lock{}, false
	}
	for _, l := range list {
		if l.Vendor == vendor {
			return l, true
		}
	}
	return Lock{}, false
}

// Installable 报告这一家（以及可选的那个平台）是否在安装表里有条目。
// vendor 必须是归一化后的厂商串；platform 为空表示「任意平台」。
func Installable(vendor, platform string) bool {
	l, ok := Lookup(vendor)
	if !ok {
		return false
	}
	if platform == "" {
		return true
	}
	_, ok = l.PlatformArtifact(platform)
	return ok
}

// VendorNames 返回安装表里的厂商串，顺序同 Catalog。
func VendorNames() []string {
	list, err := Catalog()
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, l := range list {
		out = append(out, l.Vendor)
	}
	return out
}

// KindName 归一化安装方式；空 = archive（历史 DSH 记录没写 kind）。
func (l Lock) KindName() string {
	if strings.TrimSpace(l.Kind) == "" {
		return KindArchive
	}
	return l.Kind
}

// SourceName 归一化下载源类型；空 = mirror（历史 DSH 记录只指向云鸢 CDN）。
func (l Lock) SourceName() string {
	if strings.TrimSpace(l.SourceKind) == "" {
		return SourceMirror
	}
	return l.SourceKind
}

// Platforms 返回这条记录在表里登记的平台，按固定顺序（linux-x64 / linux-arm64 / darwin-x64 /
// darwin-arm64 / win-x64），便于界面与测试稳定比较。
func (l Lock) Platforms() []string {
	set := map[string]bool{}
	switch l.KindName() {
	case KindNPMTree:
		// npm_tree 与平台无关，三个系统都算有。
		return []string{"linux-x64", "linux-arm64", "darwin-x64", "darwin-arm64", "win-x64"}
	default:
		for platform := range l.Archive {
			set[platform] = true
		}
		for platform := range l.Bundle.Platforms {
			set[platform] = true
		}
		for platform := range l.Node.Platforms {
			set[platform] = true
		}
	}
	var out []string
	for _, platform := range []string{"linux-x64", "linux-arm64", "darwin-x64", "darwin-arm64", "win-x64"} {
		if set[platform] {
			out = append(out, platform)
		}
	}
	return out
}

// PlatformArtifact 返回一个平台要下载的归档（generic archive 用；DSH 的 runtime 配对不走这里）。
func (l Lock) PlatformArtifact(platform string) (Artifact, bool) {
	if l.KindName() == KindNPMTree {
		if l.Package == "" || l.Version == "" {
			return Artifact{}, false
		}
		// npm_tree 的下载量由 npm 决定，锁定记录给不出单个归档；给一个 0 的占位让调用方区分
		// 「有这一家」与「这个平台不支持」。
		return Artifact{File: l.Package + "@" + l.Version}, true
	}
	if l.Node.Version != "" || l.Bundle.Revision > 0 { // DSH：node + bundle 两条下载物
		n, nok := l.Node.Platforms[platform]
		b, bok := l.Bundle.Platforms[platform]
		if !nok || !bok {
			return Artifact{}, false
		}
		return Artifact{File: l.BundlePath(platform), SHA256: b.SHA256, Size: n.Size + b.Size}, true
	}
	a, ok := l.Archive[platform]
	return a, ok
}

// EntryPath 返回解包后的入口相对路径。archive 要求平台有条目；npm_tree 的入口与归档无关。
func (l Lock) EntryPath(platform string) (string, bool) {
	if l.KindName() == KindArchive {
		if _, ok := l.Archive[platform]; !ok {
			return "", false
		}
	}
	entry := strings.TrimSpace(l.Entry[platform])
	if entry == "" {
		return "", false
	}
	return entry, true
}

// SelfCheckArgs 返回试运行参数；没写就是 --version。
func (l Lock) SelfCheckArgs() []string {
	if len(l.SelfCheck) == 0 {
		return []string{"--version"}
	}
	return l.SelfCheck
}

var versionToken = regexp.MustCompile(`[0-9]+[.][0-9]+[.][0-9]+(?:-[0-9A-Za-z.-]+)?`)

// VersionFromSelfCheck 从试运行输出里取版本。写了 VersionPattern 就按它的第 1 个捕获组取；
// 否则取首行里第一个形如 x.y.z 的片段——各家 --version 的前缀不一样（`codex-cli 0.1.0`、
// `2.0.14 (Claude Code)`），不假设固定格式，也绝不用整行直接比。
func (l Lock) VersionFromSelfCheck(out string) (string, bool) {
	out = strings.TrimSpace(out)
	if out == "" {
		return "", false
	}
	if pattern := strings.TrimSpace(l.VersionPattern); pattern != "" {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return "", false
		}
		m := re.FindStringSubmatch(out)
		if len(m) > 1 {
			v := strings.TrimPrefix(strings.TrimSpace(m[1]), "v")
			return v, semver.IsValid("v" + v)
		}
		if len(m) == 1 {
			v := strings.TrimPrefix(strings.TrimSpace(m[0]), "v")
			return v, semver.IsValid("v" + v)
		}
		return "", false
	}
	line := out
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	v := versionToken.FindString(line)
	if v == "" {
		return "", false
	}
	return v, true
}

// validateArchive 校验一家 generic archive 记录。
func (l Lock) validateArchive() error {
	if !validVersion(l.Version) {
		return fmt.Errorf("agents lock: version must be full semver without v: %q", l.Version)
	}
	if l.MinVersion != "" && !validVersion(l.MinVersion) {
		return fmt.Errorf("agents lock: minVersion must be full semver without v")
	}
	if l.MinVersion != "" && semver.Compare("v"+l.MinVersion, "v"+l.Version) > 0 {
		return fmt.Errorf("agents lock: minVersion exceeds version")
	}
	if !validSource(l.Source) {
		return fmt.Errorf("agents lock: source must be an HTTPS base ending in /")
	}
	if l.SourceName() == SourceMirror {
		if err := validateMirrorSource(l.Source); err != nil {
			return err
		}
		if err := validateOrigin(l.Origin, l.Version); err != nil {
			return err
		}
	} else {
		if err := validateUpstreamSource(l.Source, l.Hosts); err != nil {
			return err
		}
		if l.Origin != "" {
			return fmt.Errorf("agents lock: origin 只给 mirror 家登记（upstream 直接从 source 取）")
		}
	}
	if len(l.Archive) == 0 {
		return fmt.Errorf("agents lock: archive table must be nonempty")
	}
	for platform, a := range l.Archive {
		if _, ok := platformSuffix[platform]; !ok {
			return fmt.Errorf("agents lock: unsupported platform %q", platform)
		}
		if err := validateArtifact(l.Source, a); err != nil {
			return fmt.Errorf("agents lock: %s: %w", platform, err)
		}
		// mirror 的 CDN 路径是 <vendor>/<version>/<文件名>，与官方发布物同名、平铺一层。
		if l.SourceName() == SourceMirror && strings.Contains(a.File, "/") {
			return fmt.Errorf("agents lock: mirror artifact for %s must be a bare file name", platform)
		}
		entry, ok := l.EntryPath(platform)
		if !ok {
			return fmt.Errorf("agents lock: missing entry for %s", platform)
		}
		if !cleanRelPath(entry) {
			return fmt.Errorf("agents lock: invalid entry for %s", platform)
		}
	}
	if l.Runtime != "" && l.Runtime != RuntimeNode {
		return fmt.Errorf("agents lock: unknown runtime %q", l.Runtime)
	}
	return nil
}

// validateDSH 校验 DSH 配套的 Node 可执行文件和 bundle。
func (l Lock) validateDSH() error {
	// 历史记录没写 runtime：node + bundle 这套形态本身就意味着入口要用自带 Node 跑。
	if l.Runtime != "" && l.Runtime != RuntimeNode {
		return fmt.Errorf("agents lock: runtime archive requires runtime=node")
	}
	// 历史校验原样保留（见 git 历史里的 Validate）：主包 scoped、node/bundle 成对、
	// 文件名可推导、摘要与大小齐全、gates 自洽。
	if !strings.HasPrefix(l.Package, "@") || !strings.Contains(l.Package, "/") {
		return fmt.Errorf("agents lock: invalid scoped package")
	}
	for name, v := range map[string]string{"version": l.Version, "minVersion": l.MinVersion, "node.version": l.Node.Version} {
		if !validVersion(v) {
			return fmt.Errorf("agents lock: %s must be full semver without v: %q", name, v)
		}
	}
	if semver.Compare("v"+l.MinVersion, "v"+l.Version) > 0 {
		return fmt.Errorf("agents lock: minVersion exceeds version")
	}
	if l.Integrity != "" {
		if !strings.HasPrefix(l.Integrity, "sha512-") || len(l.Integrity) < 87 {
			return fmt.Errorf("agents lock: invalid integrity")
		}
	}
	if err := validateMirrorSource(l.Source); err != nil {
		return err
	}
	if len(l.Patches) > 1 {
		return fmt.Errorf("agents lock: duplicate patch metadata")
	}
	for _, p := range l.Patches {
		if p.File != "patches/dsh-acp-failure-data.patch" || !sha256Hex.MatchString(p.SHA256) || !sha256Hex.MatchString(p.EntrySHA256) || strings.TrimSpace(p.Purpose) == "" {
			return fmt.Errorf("agents lock: invalid patch metadata")
		}
	}
	if l.Bundle.Revision < 1 {
		return fmt.Errorf("agents lock: bundle.revision must be positive")
	}
	if len(l.Node.Platforms) == 0 || len(l.Node.Platforms) != len(l.Bundle.Platforms) {
		return fmt.Errorf("agents lock: platform tables must be nonempty and paired")
	}
	for platform, n := range l.Node.Platforms {
		suffix := ".tar.gz"
		switch platform {
		case "linux-x64", "linux-arm64", "darwin-x64", "darwin-arm64":
		case "win-x64":
			suffix = ".zip"
		default:
			return fmt.Errorf("agents lock: unsupported platform %q", platform)
		}
		if l.NodePath(platform) != "node/v"+l.Node.Version+"/node-v"+l.Node.Version+"-"+platform+suffix {
			return fmt.Errorf("agents lock: invalid node filename for %s", platform)
		}
		if !sha256Hex.MatchString(n.SHA256) {
			return fmt.Errorf("agents lock: node sha256 for %s", platform)
		}
		if n.Size <= 0 {
			return fmt.Errorf("agents lock: node size for %s", platform)
		}
		b, ok := l.Bundle.Platforms[platform]
		if !ok {
			return fmt.Errorf("agents lock: missing bundle for %s", platform)
		}
		if l.BundlePath(platform) != fmt.Sprintf("dsh/%s/r%d/dsh-%s-r%d-%s.tar.gz", l.Version, l.Bundle.Revision, l.Version, l.Bundle.Revision, platform) {
			return fmt.Errorf("agents lock: invalid bundle filename for %s", platform)
		}
		if !sha256Hex.MatchString(b.SHA256) {
			return fmt.Errorf("agents lock: bundle sha256 for %s", platform)
		}
		if b.Size <= 0 {
			return fmt.Errorf("agents lock: bundle size for %s", platform)
		}
		if b.UnpackedSize <= 0 {
			return fmt.Errorf("agents lock: unpackedSize for %s", platform)
		}
		if b.Files <= 0 {
			return fmt.Errorf("agents lock: files for %s", platform)
		}
		if b.MaxRelPath <= 0 {
			return fmt.Errorf("agents lock: maxRelPath for %s", platform)
		}
		if !sha256Hex.MatchString(b.ManifestSHA256) {
			return fmt.Errorf("agents lock: manifestSha256 for %s", platform)
		}
	}
	for platform := range l.Gates {
		if !l.Verified(platform) {
			return fmt.Errorf("agents lock: incomplete or stale gates for %s", platform)
		}
	}
	return nil
}

// validateNPMTree 校验一家 npm_tree 记录（依赖树在 Catalog 里单独用 ValidateTree 校验）。
func (l Lock) validateNPMTree() error {
	if !strings.HasPrefix(l.Package, "@") && !validPackageName(l.Package) {
		return fmt.Errorf("agents lock: invalid package name")
	}
	if !validVersion(l.Version) {
		return fmt.Errorf("agents lock: version must be full semver without v: %q", l.Version)
	}
	if l.MinVersion != "" {
		if !validVersion(l.MinVersion) {
			return fmt.Errorf("agents lock: minVersion must be full semver without v")
		}
		if semver.Compare("v"+l.MinVersion, "v"+l.Version) > 0 {
			return fmt.Errorf("agents lock: minVersion exceeds version")
		}
	}
	if err := validateUpstreamSource(l.Source, l.Hosts); err != nil {
		return err
	}
	if l.SourceName() == SourceMirror {
		return fmt.Errorf("agents lock: npm_tree 只能从官方源取（不做镜像）")
	}
	if len(l.UnpackedBytes) != len(platformSuffix) {
		return fmt.Errorf("agents lock: npm_tree needs unpackedBytes for every platform")
	}
	for platform := range platformSuffix {
		if l.UnpackedBytes[platform] <= 0 {
			return fmt.Errorf("agents lock: npm_tree unpackedBytes for %s", platform)
		}
		if entry, ok := l.Entry[platform]; !ok || !cleanRelPath(entry) {
			return fmt.Errorf("agents lock: npm_tree entry for %s", platform)
		}
	}
	return nil
}

// validateArtifact 校验一件下载物：相对路径干净、摘要与大小是真的。
func validateArtifact(source string, a Artifact) error {
	if !cleanRelPath(a.File) {
		return fmt.Errorf("invalid artifact file %q", a.File)
	}
	if !sha256Hex.MatchString(a.SHA256) {
		return fmt.Errorf("invalid sha256 for %q", a.File)
	}
	if a.Size <= 0 {
		return fmt.Errorf("invalid size for %q", a.File)
	}
	if !validSource(source) {
		return fmt.Errorf("invalid source")
	}
	return nil
}

var packageName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*(?:/[a-z0-9][a-z0-9._-]*)?$`)

func validPackageName(s string) bool { return packageName.MatchString(s) }

// cleanRelPath 拒绝绝对路径、上跳与 URL 形态。
func cleanRelPath(p string) bool {
	p = strings.TrimSpace(p)
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.Contains(p, "://") {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// validSource 是两种 source 的共同形状：HTTPS、无账号、无 query / fragment、以 / 结尾。
func validSource(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return strings.HasSuffix(u.Path, "/")
}

func validateMirrorSource(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("agents lock: invalid source")
	}
	if !validSource(raw) || u.Host != "oss-static.lumenlan.com" || !strings.HasPrefix(u.Path, "/kite-dl/runtimes/") || !strings.HasPrefix(raw, mirrorBase) {
		return fmt.Errorf("agents lock: mirror source must be on oss-static.lumenlan.com/kite-dl/runtimes/")
	}
	return nil
}

// mirrorBase 是云鸢 CDN 上运行时与 mirror 家归档的根；每家每版一个不可变目录 <vendor>/<version>/。
const mirrorBase = "https://oss-static.lumenlan.com/kite-dl/runtimes/"

// officialReleaseRepos 是 mirror 家官方 GitHub Release 所在的仓库（许可证核实时的同一份事实，
// 见 catalog.json 的 licenseBasis）。origin 只许指向这里，CI 才不会把别处的字节搬上云鸢 CDN。
var officialReleaseRepos = map[string]string{
	"codex":    "openai/codex",
	"opencode": "anomalyco/opencode",
	"kimi":     "MoonshotAI/kimi-code",
}

// validateOrigin 校验 mirror 家官方原始地址的形状：https://github.com/<owner>/<repo>/releases/download/<tag>/，
// 无用户信息 / query / fragment，tag 里带着锁定版本。是不是「本家」的仓库由 validateMirrorVendor 按厂商核。
func validateOrigin(raw, version string) error {
	u, err := url.Parse(raw)
	if err != nil || raw == "" {
		return fmt.Errorf("agents lock: mirror requires origin (official release download base)")
	}
	if u.Scheme != "https" || u.Host != "github.com" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return fmt.Errorf("agents lock: origin must be an https://github.com release download base")
	}
	parts := strings.SplitN(strings.TrimPrefix(u.Path, "/"), "/", 5)
	if len(parts) != 5 || parts[0] == "" || parts[1] == "" || parts[2] != "releases" || parts[3] != "download" {
		return fmt.Errorf("agents lock: origin must be /<owner>/<repo>/releases/download/<tag>/")
	}
	tag := strings.TrimSuffix(parts[4], "/")
	if !strings.HasSuffix(u.Path, "/") || !cleanRelPath(tag) || !strings.HasSuffix(tag, version) {
		return fmt.Errorf("agents lock: origin tag must name the locked version %s", version)
	}
	return nil
}

// validateMirrorVendor 核 mirror 家（DSH 除外）的两头：origin 落在本家官方仓库的 Release 下，
// Source 恰好是 CDN 上 <vendor>/<version>/ 这个不可变目录。
func validateMirrorVendor(vendor string, l Lock) error {
	if l.KindName() != KindArchive || l.SourceName() != SourceMirror || l.dshShaped() {
		return nil
	}
	repo, ok := officialReleaseRepos[vendor]
	if !ok {
		return fmt.Errorf("agents catalog: %s 是 mirror，但没有登记官方发布仓库", vendor)
	}
	if !strings.HasPrefix(l.Origin, "https://github.com/"+repo+"/releases/download/") {
		return fmt.Errorf("agents catalog: %s 的 origin 不在官方仓库 %s 的 Release 下", vendor, repo)
	}
	if l.Source != mirrorBase+vendor+"/"+l.Version+"/" {
		return fmt.Errorf("agents catalog: %s 的 source 应为 %s%s/%s/", vendor, mirrorBase, vendor, l.Version)
	}
	return nil
}

func validateUpstreamSource(raw string, hosts []string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("agents lock: invalid source")
	}
	if len(hosts) == 0 {
		return fmt.Errorf("agents lock: upstream source requires hosts")
	}
	allowed := false
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if !strings.Contains(h, ".") || strings.ContainsAny(h, "/ @") {
			return fmt.Errorf("agents lock: invalid upstream host %q", h)
		}
		if strings.EqualFold(u.Host, h) {
			allowed = true
		}
	}
	if !allowed {
		return fmt.Errorf("agents lock: upstream host %q is not registered in hosts", u.Host)
	}
	return nil
}

// platformSuffix 是允许的平台与归档后缀（win 用 zip，其余 tar.gz）。
var platformSuffix = map[string]string{
	"linux-x64": ".tar.gz", "linux-arm64": ".tar.gz",
	"darwin-x64": ".tar.gz", "darwin-arm64": ".tar.gz",
	"win-x64": ".zip",
}
