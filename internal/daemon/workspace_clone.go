package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/lumenlanai/kite/internal/gitremote"
	"github.com/lumenlanai/kite/wire"
)

// ── 把项目取到这台机器上──────────────────────────────────────
//
// relay 让这台机器把一个仓取下来。**它是最后一道校验，也是唯一真正会执行 git 的人**——
// relay 那侧已按账号已知的指纹校过 remote，这里仍然独立再校一遍传输形态：
// 一个 `ext::sh -c ...` 形态的 remote 会让 git 执行任意命令，那不是「取一个仓」。
//
// 🔴 凭据全程只在本机：relay 不下发任何东西，clone 用的是这台机器上已经配好的
// credential helper / SSH key。`GIT_TERMINAL_PROMPT=0` 保证鉴权不上时**立刻失败**，
// 而不是挂在一个没有人会回答的密码提示上，把 relay 那侧的等待一路拖到超时。

// defaultCloneDirName 是兜底落点的目录名（家目录之下）。
// 只有在 relay 推断不出父目录、scope 也没限定工作区根时才会用到。
const defaultCloneDirName = "kite-projects"

// cloneEnvRoot 让这台机器自己指定落点，优先于兜底默认根。
const cloneEnvRoot = "KITE_CLONE_ROOT"

var (
	// safeCloneRef 是 ref 的白名单形态。clone 之前没有仓可以拿去 `git check-ref-format`，
	// 所以这一关自己把住：不以 `-` 开头（否则 git 把它当选项）、不含 `..`、只收常见字符。
	safeCloneRef = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,254}$`)
	// scpLikeCloneRemote 是 `user@host:path` 这种写法。
	scpLikeCloneRemote = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9._-]+:[^\s]+$`)
)

// acceptableCloneRemote 报告这个 remote 能不能交给 git。
//
// 只放行四种传输 + scp 写法。**其余一律拒**，尤其是：
//   - `ext::<command>` —— git 会执行那条命令；
//   - `file://` 与本地路径 —— 那不是远端，也绕过了「账号已知的 remote」这道边界；
//   - `-` 开头 —— git 会把它当成选项。
func acceptableCloneRemote(remote string) bool {
	value := strings.TrimSpace(remote)
	if value == "" || len(value) > 2048 {
		return false
	}
	if strings.ContainsAny(value, " \t\r\n\x00") || strings.HasPrefix(value, "-") {
		return false
	}
	lowered := strings.ToLower(value)
	for _, prefix := range []string{"https://", "http://", "ssh://", "git://"} {
		if !strings.HasPrefix(lowered, prefix) {
			continue
		}
		// 🔴 URL 里嵌着**凭据**的一律拒。clone 用的是这台机器上已经配好的 git 身份——
		// 这是整条链的前提；放一个带 token 的地址进来，就等于让 relay 转发用户的凭据，
		// 而它还会落进审计与日志。哪怕是用户自己存进记忆的，也在这里挡掉。
		//
		// 分两档，因为它们不是同一件事：
		//   · http/https 上的 userinfo 几乎只有一种用途——传 token（`https://ghp_xxx@…`）；
		//   · ssh/git 上的 `git@host` 是**用户名**，是最常见的正规写法，`user:pass@` 才是凭据。
		return !gitremote.CarriesCredentials(value)
	}
	if strings.Contains(value, "://") || strings.Contains(value, "::") {
		return false
	}
	return scpLikeCloneRemote.MatchString(value) && !gitremote.CarriesCredentials(value)
}

// cloneDirNameFromRemote 从 remote 末段取目录名。
func cloneDirNameFromRemote(remote string) string {
	value := strings.TrimSpace(remote)
	value = strings.TrimSuffix(strings.TrimRight(value, "/"), ".git")
	idx := strings.LastIndexAny(value, "/:")
	if idx >= 0 {
		value = value[idx+1:]
	}
	value = strings.TrimSpace(value)
	if value == "" || value == "." || value == ".." {
		return ""
	}
	// 目录名只收安全字符：remote 是外来的字符串，末段可能带任何东西。
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.' || r == '_' || r == '-':
		default:
			return ""
		}
	}
	return value
}

// cloneParentDir 定这次落在哪个目录之下。
//
//	① relay 推断出来的父目录（每机配置 / 该机已有工作区的公共父）；
//	② scope 限定了工作区根时用第一个根——落在授权范围里最省事，也一定过得了牢笼；
//	③ 本机 KITE_CLONE_ROOT；
//	④ 家目录下的 kite-projects。
//
// 返回的目录**保证已经存在**（必要时建出来），因为 clone 的落点父目录必须先在。
func cloneParentDir(req wire.WorkspaceCloneRequest) (string, error) {
	candidates := make([]string, 0, 3)
	if dir := strings.TrimSpace(req.ParentDir); dir != "" {
		// 🔴 relay 给了落点就**只试它**，落不下就失败。
		//
		// 悄悄换一个地方看起来更「稳」，实际是替用户做了他没要求的决定：那份代码会出现在
		// 他想不到的目录里，而界面上一切正常。落点不合法是配置问题，该让它以配置问题的
		// 面目出现。
		return prepareCloneParent(dir, req.WorkspacePolicy)
	}
	if req.WorkspacePolicy != nil && len(req.WorkspacePolicy.AllowedRoots) > 0 {
		candidates = append(candidates, req.WorkspacePolicy.AllowedRoots[0])
	}
	if dir := strings.TrimSpace(os.Getenv(cloneEnvRoot)); dir != "" {
		candidates = append(candidates, dir)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, defaultCloneDirName))
	}
	var lastErr error
	for _, candidate := range candidates {
		canonical, err := prepareCloneParent(candidate, req.WorkspacePolicy)
		if err != nil {
			lastErr = err
			continue
		}
		return canonical, nil
	}
	if lastErr == nil {
		lastErr = errors.New("没有可用的落点目录")
	}
	return "", lastErr
}

// prepareCloneParent 把一个候选落点变成「已经存在、且过得了工作区牢笼」的规范路径。
func prepareCloneParent(candidate string, policy *wire.WorkspacePolicy) (string, error) {
	expanded, err := expandCloneParent(candidate)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(expanded, 0o755); err != nil {
		return "", err
	}
	// 建出来之后再规范化一次：EvalSymlinks 只对已存在的路径有意义。
	return canonicalWorkspaceForCommand(expanded, policy)
}

// expandCloneParent 把 `~` 展开成家目录，并要求绝对路径。
func expandCloneParent(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", errors.New("落点为空")
	}
	if value == "~" || strings.HasPrefix(value, "~/") || strings.HasPrefix(value, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", errors.New("落点 home 不可解析")
		}
		if value == "~" {
			value = home
		} else {
			value = filepath.Join(home, value[2:])
		}
	}
	value = filepath.FromSlash(value)
	if !filepath.IsAbs(value) {
		return "", errors.New("落点须为绝对路径")
	}
	return filepath.Clean(value), nil
}

// cloneRunner 是**真正跑 git 的那一处**。产品代码只经由它执行外部命令，
// 所以替换它之后验的仍是 runWorkspaceClone 自己那段判断与它拼出来的 argv。
var cloneRunner = func(ctx context.Context, parent string, args, env []string) ([]byte, error) {
	cmd := newSysCmd(ctx, "git", args...)
	cmd.Dir = parent
	cmd.Env = env
	return cmd.CombinedOutput()
}

// runWorkspaceClone 执行一次 clone，回这台机器认可的规范路径。
//
// 落点已经有同一个仓时不重复取（AlreadyPresent）；有别的东西时拒绝——
// **绝不往一个已经有内容的目录里灌**，那会毁掉用户放在那里的东西。
func runWorkspaceClone(req wire.WorkspaceCloneRequest) wire.WorkspaceCloneResponse {
	response := wire.WorkspaceCloneResponse{ReqID: req.ReqID, Remote: req.Remote}
	if !acceptableCloneRemote(req.Remote) {
		response.ErrorCode = wire.WorkspaceCloneErrRemoteRejected
		response.Message = "这个仓库地址的形式不被接受"
		return response
	}
	ref := strings.TrimSpace(req.Ref)
	if ref != "" && (!safeCloneRef.MatchString(ref) || strings.Contains(ref, "..")) {
		response.ErrorCode = wire.WorkspaceCloneErrRemoteRejected
		response.Message = "分支名的形式不被接受"
		return response
	}
	name := strings.TrimSpace(req.Name)
	if name != "" {
		if cleaned := cloneDirNameFromRemote(name); cleaned != "" {
			name = cleaned
		} else {
			name = ""
		}
	}
	if name == "" {
		name = cloneDirNameFromRemote(req.Remote)
	}
	if name == "" {
		response.ErrorCode = wire.WorkspaceCloneErrRemoteRejected
		response.Message = "从这个地址取不出一个目录名"
		return response
	}

	parent, err := cloneParentDir(req)
	if err != nil {
		response.ErrorCode = wire.WorkspaceCloneErrDestRejected
		response.Message = err.Error()
		return response
	}
	dest := filepath.Join(parent, name)

	if existing, occupied := existingCloneAt(dest, req.Remote); occupied {
		if existing != "" {
			response.CanonicalWorkspace = existing
			response.AlreadyPresent = true
			return response
		}
		response.ErrorCode = wire.WorkspaceCloneErrDestOccupied
		response.Message = "落点已经被别的东西占着"
		return response
	}

	ctx, cancel := context.WithTimeout(
		context.Background(), wire.WorkspaceCloneMaxServeSeconds*time.Second,
	)
	defer cancel()
	args := []string{"clone", "--origin", "origin"}
	if ref != "" {
		args = append(args, "--branch", ref)
	}
	// `--` 之后 git 不再把参数当选项。remote 已经过白名单，这一条是第二层。
	args = append(args, "--", req.Remote, dest)
	// 🔴 鉴权不上要**立刻失败**，不能挂在一个没人会回答的提示上：那会把 relay 那侧的
	// 等待一路拖到超时，而用户看到的只是「取不到」，看不出是缺凭据。
	env := append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=",
		"SSH_ASKPASS=",
		"GCM_INTERACTIVE=never",
	)
	output, runErr := cloneRunner(ctx, parent, args, env)
	if runErr != nil {
		if ctx.Err() != nil {
			response.ErrorCode = wire.WorkspaceCloneErrTimeout
			response.Message = "取仓库超时"
			return response
		}
		response.ErrorCode = wire.WorkspaceCloneErrFailed
		response.Message = trimCloneOutput(string(output))
		return response
	}
	canonical, err := canonicalWorkspaceForCommand(dest, req.WorkspacePolicy)
	if err != nil {
		// 取下来了，却落在授权范围之外：这是配置问题，如实回码。目录留着不删——
		// 删掉用户机器上的目录不是这条链该做的事。
		response.ErrorCode = wire.WorkspaceCloneErrDestRejected
		response.Message = err.Error()
		return response
	}
	response.CanonicalWorkspace = canonical
	return response
}

// existingCloneAt 看落点上已经有什么。
//
//	(path, true)  —— 已经是同一个仓的 checkout，直接用；
//	("", true)    —— 有别的东西，落点被占；
//	("", false)   —— 空的 / 不存在，可以 clone。
func existingCloneAt(dest, remote string) (string, bool) {
	info, err := os.Stat(dest)
	if err != nil {
		return "", false
	}
	if !info.IsDir() {
		return "", true
	}
	entries, err := os.ReadDir(dest)
	if err != nil {
		return "", true
	}
	if len(entries) == 0 {
		// 空目录：git clone 接受它。
		return "", false
	}
	// 🔴 先确认这个目录**自己**是一个仓。
	//
	// `git -C <dir>` 会沿着父目录一路往上找：落点如果坐在另一个仓库里面（用户把落点配在
	// 某个 checkout 之下，或者临时目录恰好在一个仓内），问出来的 origin 是**父仓**的。
	// 那会把一个装着别的东西的普通目录认成「同一个仓的 checkout」，于是 clone 被跳过，
	// 而那个目录被当成工作区交回去——活就跑在了它里面。
	if _, err := os.Stat(filepath.Join(dest, ".git")); err != nil {
		return "", true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := newSysCmd(ctx, "git", "-C", dest, "remote", "get-url", "origin").Output()
	if err != nil {
		return "", true
	}
	if !sameGitRemote(strings.TrimSpace(string(out)), remote) {
		return "", true
	}
	canonical, err := canonicalWorkspacePath(dest)
	if err != nil {
		return "", true
	}
	return canonical, true
}

// sameGitRemote 报告落点上那个仓的 origin 与 relay 让取的是不是同一个。
//
// 归一化走 internal/gitremote —— 与 relay 认「同一个项目」用的是同一把尺（单一来源）。
// 两边各写一份的话，对同一个 remote 得出不同结论时没有任何地方会报错。
// 认不出指纹（本地路径之类）时退回逐字节比较：那种 remote 本来就不参与认亲。
func sameGitRemote(existing, wanted string) bool {
	left, right := gitremote.Normalize(existing), gitremote.Normalize(wanted)
	if left != "" && right != "" {
		return strings.EqualFold(left, right)
	}
	return strings.TrimSpace(existing) == strings.TrimSpace(wanted)
}

// trimCloneOutput 把 git 的输出收到一行可读的长度。
//
// 🔴 它会被送回 relay 并可能出现在界面上，所以只留最后一段有用的，
// 并且**不带路径以外的任何环境细节**。
func trimCloneOutput(raw string) string {
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if len(line) > 300 {
			line = line[:300]
		}
		return line
	}
	return "git clone 失败"
}
