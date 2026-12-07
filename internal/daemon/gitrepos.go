package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/internal/gitremote"
	"github.com/lumenlanai/kite/wire"
)

// ── git 仓库扫描（起会话目录选择的「Git 仓库视图」）────────────────────────────
//
// 用户真实工作区几乎都是 git 仓：与其让用户从家目录翻多层目录，不如把「家目录（或安全工作区前缀）
// 下的 git 仓」直接列出来一键选。预算硬上界（时长/访问目录数/仓数）——扫描是尽力而为的便利，
// 超窗如实标 Truncated，绝不拖死请求或吃满磁盘 IO。
//
// 抗挂死双保险：① 单次 Stat/ReadDir 走 guardedFS 逐操作 deadline（macOS TCC 授权
// 待决 / 断连挂载可把一次 syscall 挂到天荒地老，循环顶部查预算拦不住）；② 扫描主体挪进 walker
// goroutine，顶层在「预算 + 宽限」硬顶强制返回已积累的部分结果——即便 walker 意外卡死，响应也
// **必定发出**（协议无黑洞）。

const (
	gitScanMaxDepth   = 4                       // 相对根的最大深度（~/a/b/c/repo）
	gitScanMaxRepos   = 200                     // 仓数上限
	gitScanMaxVisited = 20000                   // 访问目录数上限
	gitScanBudget     = 2500 * time.Millisecond // 家目录作为一个扫描根，其扫描时间由该预算限制。
	gitScanOpTimeout  = 500 * time.Millisecond  // 单次 Stat/ReadDir 上界（慢盘容忍 vs 预算内浪费窗口的权衡，可调）
	gitScanGrace      = 1 * time.Second         // 顶层硬顶宽限：预算 + 本值后不等 walker、强制回部分结果
	// gitScanRootBudget 是每个**额外**扫描根追加的预算。
	// Windows 多盘扫描把根数从 1 提到「固定盘数 + 1」，还按原来那 2.5s 扫就是把同一份预算
	// 摊薄到几个盘上——那不叫扫了多盘，叫每个盘都扫不完。
	gitScanRootBudget = 750 * time.Millisecond
	// gitScanBudgetMax 由 wire.DirListMaxServeMillis 反推：**硬顶 = 预算 + 宽限**，
	// 绝不越过那个公共锚（否则 web 会先于 daemon 放弃，用户拿到「超时」而不是部分结果）。
	// 它是算出来的、不是又写死一个数——两处各写一个数正是那条不变量会悄悄失效的方式。
	gitScanBudgetMax = time.Duration(wire.DirListMaxServeMillis)*time.Millisecond - gitScanGrace
)

// gitScanBudgetFor 按扫描根数放大单根基准预算，并在 gitScanBudgetMax 处截断。
func gitScanBudgetFor(base time.Duration, roots int) time.Duration {
	if roots <= 1 {
		return base
	}
	budget := base + time.Duration(roots-1)*gitScanRootBudget
	if budget > gitScanBudgetMax {
		return gitScanBudgetMax
	}
	return budget
}

// gitScanSkipDirs 扫描剪枝：体量大 / 必无用户仓的目录。隐藏目录（.xxx）另行统一跳过。
//
// 🔴 键一律小写，查询走 skipScanDir。此前是大小写敏感直查，在 Windows 上
// 会漏匹配——那儿文件名不区分大小写，同一个目录可以是 `Program Files` 也可以是
// `PROGRAM FILES`，而漏掉的代价不是少剪一枝，是整个 C:\Windows 子树被扫进预算里。
// 从家目录起扫时这一层几乎碰不到，从盘根起扫则每次都碰到，所以它随多盘扫描一起变成真问题。
var gitScanSkipDirs = map[string]bool{
	"node_modules": true, "vendor": true, "dist": true, "build": true, "target": true,
	"library": true, "applications": true, "appdata": true, "snap": true,
	"__pycache__": true, "venv": true, "music": true, "movies": true, "pictures": true,
	// Windows 盘根下的系统与保留目录：用户的仓不会在这里，而它们都很大。
	"windows": true, "windows.old": true, "program files": true, "program files (x86)": true,
	"programdata": true, "$recycle.bin": true, "system volume information": true,
	"recovery": true, "perflogs": true, "msocache": true, "config.msi": true,
	"$windows.~bt": true, "$windows.~ws": true, "$sysreset": true,
}

// skipScanDir 判断一个目录名是否该被剪掉。大小写不敏感：Windows 文件名不区分大小写，
// 而剪枝表判断错的代价是整棵子树进预算，不是少剪一枝。
func skipScanDir(name string) bool {
	return gitScanSkipDirs[strings.ToLower(name)]
}

// scanGitRepos 扫描 Prefixes（空 = 家目录）下的 git 仓库，按活跃度（.git 修改时间）倒序。
// Prefixes 由 relay 权威覆写（受限 scope 只在安全工作区内扫），daemon 不做越权判定、只做 FS 读。
func scanGitRepos(req wire.DirListRequest) wire.DirListResponse {
	return scanGitReposFS(req, guardedFS{inner: osFS{}, opTimeout: gitScanOpTimeout}, gitScanBudget)
}

// repoHit 是一次扫描命中（内部态）。
type repoHit struct {
	name, path string
	mtime      time.Time
}

// validGitMarker rejects mount placeholders and other stray `.git` entries. A normal
// worktree has a non-empty .git/HEAD; linked worktrees/submodules use a non-empty
// `.git` file containing the gitdir pointer. Merely finding a filesystem node named
// `.git` is not enough: Codex' sandbox, for example, may create an empty mount target
// at the workspace root without initializing a repository.
func validGitMarker(fs fsOps, repoPath string) (time.Time, bool, error) {
	markerPath := filepath.Join(repoPath, ".git")
	marker, err := fs.Stat(markerPath)
	if err != nil {
		return time.Time{}, false, err
	}
	if marker.IsDir() {
		head, headErr := fs.Stat(filepath.Join(markerPath, "HEAD"))
		if headErr != nil {
			return time.Time{}, false, headErr
		}
		if head.IsDir() || head.Size() == 0 {
			return time.Time{}, false, nil
		}
		return marker.ModTime(), true, nil
	}
	if marker.Mode().IsRegular() && marker.Size() > 0 {
		return marker.ModTime(), true, nil
	}
	return time.Time{}, false, nil
}

// gitScanState 是 walker 与顶层硬顶共享的扫描进度：walker 边扫边落，顶层超窗时按当前快照回包。
type gitScanState struct {
	mu        sync.Mutex
	hits      []repoHit
	truncated bool
}

func (s *gitScanState) add(h repoHit) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hits = append(s.hits, h)
	return len(s.hits) >= gitScanMaxRepos
}

func (s *gitScanState) markTruncated() {
	s.mu.Lock()
	s.truncated = true
	s.mu.Unlock()
}

func (s *gitScanState) snapshot() ([]repoHit, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]repoHit(nil), s.hits...), s.truncated
}

// scanGitReposFS 是 scanGitRepos 的可注入实现：fs 决定逐操作行为（生产 =
// guardedFS 带 500ms deadline；单测注入可控挂死 fake），budget 决定 walker 自身预算；顶层在
// budget+gitScanGrace 硬顶——无论 walker 死活，响应**必定**在有限时间内返回（部分结果 + Truncated）。
func scanGitReposFS(req wire.DirListRequest, fs fsOps, budget time.Duration) wire.DirListResponse {
	resp := wire.DirListResponse{ReqID: req.ReqID, Entries: []wire.DirEntry{}, Repos: []wire.GitRepoEntry{}}
	roots := req.Prefixes
	if len(roots) == 0 {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			resp.Error = "取不到家目录，无法扫描"
			return resp
		}
		roots = defaultGitScanRoots(home, runtime.GOOS, "/home", os.ReadDir, fixedVolumesFn)
	}
	if req.WorkspacePolicy != nil {
		canonicalRoots := make([]string, 0, len(roots))
		for _, root := range roots {
			resolved, ok := resolveDirPath(expandHome(root))
			if !ok {
				resp.Error = "git 扫描根路径无效"
				return resp
			}
			canonicalRoot, err := canonicalWorkspaceWithinPolicy(resolved, req.WorkspacePolicy)
			if err != nil {
				// A single unresolvable/unauthorized restricted root invalidates the whole request;
				// silently scanning the remaining roots would turn a broken policy into a partial allow.
				resp.Error = "git 扫描根未获 relay 工作区授权"
				return resp
			}
			canonicalRoots = append(canonicalRoots, canonicalRoot)
		}
		roots = canonicalRoots
	}
	// git 响应也必须携带一个可判定的绝对路径：relay 会按 Path 做响应侧 workspace scope
	// 收窄。空 Path 会令合法的受限 grantee 响应被 fail-close 丢弃；owner web 也会把空路径
	// 渲染成“加载中”。扫描内容已经被上面的权威 roots/policy 限定，首个根可作为响应锚点。
	if len(roots) > 0 {
		if root, ok := resolveDirPath(expandHome(roots[0])); ok {
			resp.Path = root
		}
	}

	// 盘符切换条：git 视图此前**不带 Volumes**（只有浏览视图带），于是 Windows 用户在这一屏
	// 既看不到别的盘的仓、也没有手动换盘那条逃生路。与浏览视图同一口径：
	// 列全部盘符（含 U 盘 / 网络盘）——这一条是给用户点的，不是扫描根。
	resp.Volumes = volumesFn()

	// 预算按根数放大：多盘扫描下根数是「固定盘数 + 1」，沿用单根那 2.5s 等于每个盘都扫不完。
	budget = gitScanBudgetFor(budget, len(roots))
	st := &gitScanState{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		gitScanWalk(roots, fs, budget, st, runtime.GOOS)
	}()
	select {
	case <-done:
	case <-time.After(budget + gitScanGrace):
		// walker 意外卡死（如注入的 fs 无逐操作 deadline）：不等它，按已积累快照回包。
		// walker goroutine 泄漏有界（挂死 syscall 归位后自然退出），绝不无响应。
		st.markTruncated()
	}
	hits, truncated := st.snapshot()
	sort.Slice(hits, func(i, j int) bool { return hits[i].mtime.After(hits[j].mtime) })
	remotes := collectRepoRemotes(hits)
	for _, h := range hits {
		resp.Repos = append(resp.Repos, wire.GitRepoEntry{
			Name: h.name, Path: h.path, Remote: remotes[h.path],
		})
	}
	resp.Truncated = truncated
	return resp
}

// ── remote 采集────────────────────────────────────
//
// 两台机器扫出同一个 remote 就是同一个项目，跨机映射白送。取法与既有的
// `git rev-parse --git-common-dir` 同一类：**固定 argv、不过 shell**（红线）。
//
// 预算是硬的：一次扫描可以命中两百个仓，每个都 fork 一次 git 会把这条本来
// 「尽力而为的便利」变成拖死请求的东西。总预算用完就停，剩下的留空——
// 空 remote 是一条正常路径（那个仓照样能选，只是不参与自动认亲），不是错误。
const (
	repoRemoteTotalBudget = 1500 * time.Millisecond
	repoRemoteOpTimeout   = 300 * time.Millisecond
	repoRemoteMaxProbes   = 60
)

func collectRepoRemotes(hits []repoHit) map[string]string {
	out := make(map[string]string, len(hits))
	deadline := time.Now().Add(repoRemoteTotalBudget)
	for i, h := range hits {
		if i >= repoRemoteMaxProbes || !time.Now().Before(deadline) {
			return out
		}
		if remote := repoRemoteURL(h.path, deadline); remote != "" {
			out[h.path] = remote
		}
	}
	return out
}

// repoRemoteURL 读一个仓的 origin 地址。没连远端（新建仓、纯本地仓）时 git 以非零退出，
// 那不是故障，回空串即可。
func repoRemoteURL(path string, deadline time.Time) string {
	timeout := repoRemoteOpTimeout
	if remaining := time.Until(deadline); remaining < timeout {
		if remaining <= 0 {
			return ""
		}
		timeout = remaining
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := newSysCmd(ctx, "git", "-C", path, "remote", "get-url", "origin")
	// 关掉交互：凭据助手弹窗会把这条尽力而为的探测挂成一次超时。
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	remote := strings.TrimSpace(string(out))
	if len(remote) > 1024 {
		return ""
	}
	return remote
}

// workspaceRemoteTimeout 是起会话时读一次 origin 的时间上限。它在「会话已起来」的回报路径上，
// 宁可读不到（留空 = 不知道），也不能让一次起会话因为一个慢盘或卡住的 git 变慢。
const workspaceRemoteTimeout = repoRemoteOpTimeout

// workspaceRemoteOf 读会话工作目录所在仓的 origin 地址，随 session.started 上报给 relay 认项目。
//
// 留空的情形都是「不知道」而不是「没有项目」：路径为空、不是 git 仓、没有 origin、读超时、地址过长。
// 地址里嵌着凭据（https://token@host/…）也留空——凭据不上线，relay 也就不会把它记进账号。
func workspaceRemoteOf(workspace string) string {
	workspace = strings.TrimSpace(workspace)
	if workspace == "" {
		return ""
	}
	remote := repoRemoteURL(workspace, time.Now().Add(workspaceRemoteTimeout))
	if remote == "" || gitremote.CarriesCredentials(remote) {
		return ""
	}
	return remote
}

// defaultGitScanRoots 给出「用户没指定前缀时该从哪儿开始扫」。两条平台规则，各自独立：
//
//   - **Windows**：扫描家目录和所有本地固定盘的根目录。家目录只覆盖它所在的盘
//     （几乎总是 C:），而 Windows 用户大量把仓放在 D:\ / E:\ 上——那些盘与家目录没有公共父目录，
//     扫描需将它们单独列为根。
//     此前所有非 Linux 平台都在这里直接 return 家目录一个根。
//     家目录仍排第一位：BFS 从各根同时铺开，把它放前面能让最常用的仓先被命中；同时家目录下的仓
//     深度从家目录起算（C:\Users\me\Projects\kite 是 2 层），从盘根起算则正好压在深度上限上。
//     只取固定盘（listFixedVolumes），网络盘与光驱不进扫描根——理由见 listFixedVolumes。
//   - **Linux + root 家目录**：daemon 以 root 常驻、但仓库属于 /home 下的登录用户，故把 /home 的
//     直接子目录追加为扫描根。不做全盘发现，符号链接与隐藏目录不纳入（避免跨树与噪声）。
//
// 两条都只在**未配置受限 Prefixes** 时生效：受限 scope 在上层直接使用其权威 Prefixes，
// 根本走不到这里，故此处扩根绝不会扩大授权面。后续 walker 仍受深度 / 目录数 / 时长上限约束。
func defaultGitScanRoots(
	home, goos, userHomesRoot string,
	readDir func(string) ([]os.DirEntry, error),
	fixedVolumes func() []string,
) []string {
	roots := []string{home}
	switch goos {
	case "windows":
		homeKey := scanPathKey(home, goos)
		for _, vol := range fixedVolumes() {
			if key := scanPathKey(vol, goos); key != "" && key != homeKey {
				roots = append(roots, vol)
			}
		}
		return roots
	case "linux":
		if filepath.Clean(home) != "/root" {
			return roots
		}
		entries, err := readDir(userHomesRoot)
		if err != nil {
			return roots
		}
		for _, entry := range entries {
			if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			roots = append(roots, filepath.Join(userHomesRoot, entry.Name()))
		}
		sort.Strings(roots[1:])
		return roots
	default:
		return roots
	}
}

// scanPathKey 是「这两个路径是不是同一个目录」的判定键。
//
// 🔴 Windows 文件名不区分大小写，C:\Users 与 c:\users 是同一个目录。多盘扫描下家目录那条
// 支路与 C:\ 盘根那条支路**必然会相遇**（C:\ → C:\Users → C:\Users\me …），不按平台归一
// 就会把同一个仓收两遍，用户在列表里看到两条一模一样的项。
func scanPathKey(p, goos string) string {
	cleaned := filepath.Clean(strings.TrimSpace(p))
	if goos == "windows" {
		return strings.ToLower(cleaned)
	}
	return cleaned
}

// gitScanWalk 是扫描主体（walker goroutine 内跑）：BFS 让浅层仓（常用）先见；预算命中即止。
// 单次 Stat/ReadDir 超时（errFSOpTimeout）＝该目录不可达（TCC 授权待决 / 挂载无响应）：标截断、
// 跳过整个子树、**绝不重试同一目录**——泄漏的 worker goroutine 数以挂死目录数为上界。
func gitScanWalk(roots []string, fs fsOps, budget time.Duration, st *gitScanState, goos string) {
	deadline := time.Now().Add(budget)
	visited := 0
	type qitem struct {
		path  string
		depth int
	}
	// seen 是多根扫描的去重集：家目录与它所在盘的盘根是两条会相遇的支路，
	// 不去重就会把同一个仓收两遍，也会把同一棵子树的遍历成本付两次。
	seen := make(map[string]bool)
	var queue []qitem
	enqueue := func(path string, depth int) {
		key := scanPathKey(path, goos)
		if key == "" || seen[key] {
			return
		}
		seen[key] = true
		queue = append(queue, qitem{path, depth})
	}
	for _, r := range roots {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		if abs, err := filepath.Abs(expandHome(r)); err == nil {
			enqueue(filepath.Clean(abs), 0)
		}
	}
	for len(queue) > 0 {
		if time.Now().After(deadline) || visited >= gitScanMaxVisited {
			st.markTruncated()
			return
		}
		cur := queue[0]
		queue = queue[1:]
		visited++
		// 本目录是否 git 仓：必须验证真实元数据，不能把沙箱创建的空 .git 挂载点当仓库。
		if gitMTime, valid, err := validGitMarker(fs, cur.path); err == nil && valid {
			if full := st.add(repoHit{name: filepath.Base(cur.path), path: cur.path, mtime: gitMTime}); full {
				// 恰满仓数上限：仅当还有待访问目录时才标截断（恰好 200 仓全扫完 ≠ 列表不全，与旧行为一致）。
				if len(queue) > 0 {
					st.markTruncated()
				}
				return
			}
			// 默认仓内不再下钻（嵌套 submodule 噪声大、价值低）。
			// 例外：**扫描根自身即是 git 仓**（cur.depth==0，如家目录挂了 dotfiles 仓）时仍下钻——否则根仓会
			// 遮蔽其下所有子仓，列表只剩根一项（用户反馈：家目录自身是仓 → 子仓全丢，无法定位目标仓）。
			// 子仓自身在更深处（depth>0）命中本分支时仍 continue，故 submodule 防噪不破。
			if cur.depth > 0 {
				continue
			}
		} else if errors.Is(err, errFSOpTimeout) {
			// 目录不可达（授权待决/挂载挂起）：诚实标截断，跳过子树（不 ReadDir——那只会再挂 500ms 并多漏一条 goroutine）。
			st.markTruncated()
			continue
		}
		if cur.depth >= gitScanMaxDepth {
			continue
		}
		entries, err := fs.ReadDir(cur.path)
		if err != nil {
			if errors.Is(err, errFSOpTimeout) {
				st.markTruncated()
			}
			continue // 无权限/消失/超时：跳过不失败
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			name := e.Name()
			if strings.HasPrefix(name, ".") || skipScanDir(name) {
				continue
			}
			enqueue(filepath.Join(cur.path, name), cur.depth+1)
		}
	}
}

// expandHome 把 ~ / ~/xxx 展开为家目录路径（与 listDir 同语义）。
func expandHome(p string) string {
	if p == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
		return p
	}
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}
