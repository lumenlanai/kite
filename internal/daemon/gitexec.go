package daemon

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// ── 会话工作区受控 git 写命令直执行──────────────────────────────
//
// 与读侧 gitstatus.go 同源约束的**写命令面**：固定 argv、零 shell、零用户输入拼接、极窄白名单
// （fetch / pull --ff-only / push / switch / switch -c），破坏性子命令（push --force* / reset --hard /
// branch -D / checkout -f / clean）一律**不在白名单**——只能经 agent 注入在其原生审批流执行。
//
// 执行前**再自查干净门**（TOCTOU：web 预判与真执行间可能被 agent 写脏）——非干净拒直执行、回包
// refused=clean 让 web 回退注入路交 agent（处理 stash / 合并冲突）。分支名先经**只读本地分支
// 白名单**精确校验存在、再作**单一 argv 参数**传入（沿读侧恶意形状整体单参数传递断言，绝不进
// 命令字符串拼接）。relay 侧 grantee 禁写 + owner/会话可见性/workspace scope 三重守门 + 每条落
// audit（见 relay app.go / audit）。
//
// 受限 Git 操作的安全边界：
//   - RCE 面收敛：固定 argv + 零 shell + 4 子命令白名单 + 破坏性排除 + 分支名白名单校验后单 argv。
//   - 每条子命令通过 exec.CommandContext 限时。guardedHandler 的总截止时间保证请求能返回。
//   - 干净门：既是产品语义（脏树交 agent 处理 stash/冲突）也是安全闸（防脏树直跑丢改动/落交互合并）。

const (
	// gitExecCleanTimeout —— 执行前干净门自查（status --porcelain）预算（本地、快）。
	gitExecCleanTimeout = 3 * time.Second
	// gitExecLocalTimeout —— 本地写命令（switch）预算。
	gitExecLocalTimeout = 8 * time.Second
	// gitExecNetTimeout —— 网络写命令（fetch / pull / push）预算：撞真实远端 + 慢网，给宽预算。
	gitExecNetTimeout = 20 * time.Second
	// gitExecHardCap —— 整个 git.exec 请求硬顶（干净门 + 分支校验 + 写命令 + 重采状态总预算），
	// 超窗回诚实 refused=timeout，协议无黑洞。取宽于最坏单链（sync：干净3 + pull11 + push11 + 重采3 = 28s）。
	gitExecHardCap = 30 * time.Second
)

// gitSyncNetTimeout —— sync 复合 op 内单条网络子命令（pull --ff-only / push）预算。
// 收紧于常规 20s：sync 一次跑两条网络子命令，须让总链稳落 gitExecHardCap 内——最坏
// 干净门3 + pull11 + push11 + 重采3 = 28s < 30s，daemon 恒先回；慢网/大仓超窗诚实回 refused=timeout。
// 用 var 而非 const：单测可临时压到毫秒级验超时分支，不真等 11s（生产值不变）。
var gitSyncNetTimeout = 11 * time.Second

// gitExecGuarded 是读循环外的安全入口：整体硬顶兜底，超窗回诚实超时（带 ReqID/SessionID/Workspace + Op）。
var gitExecGuarded = guardedHandler(gitExecHardCap, gitExec, func(req wire.GitExecRequest) wire.GitExecResponse {
	return wire.GitExecResponse{
		ReqID: req.ReqID, SessionID: req.SessionID, Workspace: req.Workspace, Op: req.Op,
		Refused: wire.GitExecRefusedTimeout,
	}
})

// gitExec 执行一条受控 git 写命令（生产入口：真 git 子进程）。
func gitExec(req wire.GitExecRequest) wire.GitExecResponse {
	return gitExecWith(req, runGitCmd)
}

// gitExecWith 是可注入实现（单测注入 runner 模拟输出 / 挂死 / 失败 / 脏树）。
func gitExecWith(req wire.GitExecRequest, run gitRunner) wire.GitExecResponse {
	resp := wire.GitExecResponse{ReqID: req.ReqID, SessionID: req.SessionID, Workspace: req.Workspace, Op: req.Op}
	ws := strings.TrimSpace(req.Workspace)
	if ws == "" {
		resp.Error = "会话未登记工作区路径"
		return resp
	}
	if abs, ok := resolveDirPath(ws); ok {
		ws = abs
	}
	if req.WorkspacePolicy != nil {
		canonical, err := canonicalWorkspaceWithinPolicy(ws, req.WorkspacePolicy)
		if err != nil {
			resp.Refused = wire.GitExecRefusedScope
			resp.Error = "工作区未获 relay 授权"
			return resp
		}
		ws = canonical
		resp.Workspace = canonical
	}

	// ① 白名单硬门：非白名单子命令一律拒（daemon 终判，即便 relay 已过滤——防御纵深，共用 wire 白名单）。
	if !wire.IsAllowedGitOp(req.Op) {
		resp.Refused = wire.GitExecRefusedWhitelist
		return resp
	}

	// ② 干净门自查（TOCTOU 兜底 + 安全闸）：执行前再采一次 status --porcelain，非干净拒直执行。
	//    脏树直跑 pull/switch 可能丢改动 / 落交互式合并；push 虽不动工作区，但按统一「干净→机械、
	//    脏→交 agent」语义一并拒、回退注入路（web 已按 dirtyTotal 预判，这里是权威兜底）。
	cleanCtx, cleanCancel := context.WithTimeout(context.Background(), gitExecCleanTimeout)
	defer cleanCancel()
	statusOut, statusErr := run(cleanCtx, ws, "status", "--porcelain")
	if statusErr != nil {
		switch {
		case cleanCtx.Err() != nil:
			resp.Refused = wire.GitExecRefusedTimeout
		case isNotGitRepo(statusErr):
			resp.Error = "该工作区不是 git 仓库"
		case errors.Is(statusErr, exec.ErrNotFound):
			resp.Error = "该机器未安装 git"
		default:
			resp.Error = "git 状态获取失败：" + statusErr.Error()
		}
		return resp
	}
	if strings.TrimSpace(statusOut) != "" {
		resp.Refused = wire.GitExecRefusedClean // 工作区有改动：拒直执行、回退注入
		return resp
	}

	// ②' sync 复合 op：pull-first（pull --ff-only = fetch + 快进 → push → 重采）。
	//     从根上修 web「用陈旧 behind 计数裸 push」缺口——先拉后推，远端领先自动整合、本地领先自动推送，
	//     分叉 / 非快进一律走结构化 refused=diverged 交终端 rebase（绝不透传 git hint 原文）。
	if req.Op == wire.GitOpSync {
		return gitSyncFlow(resp, ws, run)
	}

	// ③ 构造固定 argv + 选超时（分支名先经只读白名单校验、再作单一 argv 参数）。
	argv, timeout, refuse := gitExecArgv(req.Op, req.Branch, ws, run)
	if refuse != "" {
		resp.Refused = refuse
		return resp
	}

	// ④ 执行写命令。
	execCtx, execCancel := context.WithTimeout(context.Background(), timeout)
	defer execCancel()
	if _, err := run(execCtx, ws, argv...); err != nil {
		if execCtx.Err() != nil {
			resp.Refused = wire.GitExecRefusedTimeout
			return resp
		}
		resp.Error = "git " + req.Op + " 失败：" + err.Error()
		return resp
	}
	resp.Ok = true

	// ⑤ 执行后重采 ahead/behind（成功后 web 直接反映归零）；采不到不算失败（动作已成功）。
	reCtx, reCancel := context.WithTimeout(context.Background(), gitExecCleanTimeout)
	defer reCancel()
	if out, err := run(reCtx, ws, "status", "--porcelain=v2", "--branch"); err == nil {
		var s wire.GitStatusResponse
		parsePorcelainV2(out, &s)
		resp.Ahead = s.Ahead
		resp.Behind = s.Behind
	}
	return resp
}

// gitExecArgv 把受控 op 翻成固定 argv + 超时；switch 分支名先经只读本地分支白名单精确校验存在，
// 再作**单一 argv 参数**传入（不进命令字符串拼接）。返回 refuse 非空表示拒执行（whitelist）。
func gitExecArgv(op, branch, ws string, run gitRunner) (argv []string, timeout time.Duration, refuse string) {
	switch op {
	case wire.GitOpFetch:
		return []string{"fetch"}, gitExecNetTimeout, ""
	case wire.GitOpPull:
		// --ff-only：仅快进；diverged（非 ff）即失败，web 回退注入交 agent rebase/合并。
		return []string{"pull", "--ff-only"}, gitExecNetTimeout, ""
	case wire.GitOpPush:
		return []string{"push"}, gitExecNetTimeout, ""
	case wire.GitOpSwitch:
		b := strings.TrimSpace(branch)
		if b == "" {
			return nil, 0, wire.GitExecRefusedWhitelist
		}
		// 防御纵深（security-review 硬门追加）：拒 `-` 起头的分支名。git ref 名虽极少以 `-` 起头，
		// 但可经 `git update-ref refs/heads/-x` 造出并混进 `git branch --format` 输出——单 argv 传入
		// `git switch -x` 会被当选项解析（今天 switch 无 exec 类选项、至多 rc≠0 空转、且仅 owner 可达，
		// 不构成越权；但若将来白名单扩入带危险旗标的 op 就会咬人）。此处一票否决，让分支名恒作纯位置参数。
		if strings.HasPrefix(b, "-") {
			return nil, 0, wire.GitExecRefusedWhitelist
		}
		// 只读本地分支白名单：目标分支已存在本地分支 → 直切（不存在的名字不可凭空直执行）。
		bCtx, bCancel := context.WithTimeout(context.Background(), gitExecCleanTimeout)
		defer bCancel()
		branches, err := collectLocalBranches(bCtx, ws, run)
		if err != nil {
			return nil, 0, wire.GitExecRefusedWhitelist
		}
		if containsExact(branches, b) {
			return []string{"switch", b}, gitExecLocalTimeout, "" // b 作单一 argv 参数（且已排除 `-` 起头）
		}
		// 本地无同名 → 查远端分支白名单：命中则建跟踪分支切过去。
		// 此前这里直接拒，导致远端真实存在的分支不可切；web 遂把它当「新建分支」走 switch -c
		// 从当前 HEAD 派生同名空壳分支（R4）。此路让「切到远端分支」成为可直执行的机械动作。
		rCtx, rCancel := context.WithTimeout(context.Background(), gitExecCleanTimeout)
		defer rCancel()
		remotes, rErr := collectRemoteBranches(rCtx, ws, run)
		if rErr != nil {
			return nil, 0, wire.GitExecRefusedWhitelist
		}
		ref, ok := resolveRemoteTrackingRef(b, remotes)
		if !ok {
			return nil, 0, wire.GitExecRefusedWhitelist
		}
		// `switch --track <remote>/<b>` 显式建跟踪分支（不依赖 DWIM——DWIM 在多 remote 同名时会
		// 拒或猜，此处已由 resolveRemoteTrackingRef 明确定位单一 ref）。ref 经两道 `-` 起头剔除
		// （collectRemoteBranches 源头 + resolveRemoteTrackingRef 自洽守卫），作单一 argv 参数。
		//
		// 本地超时预算：`--track` 从**已 fetch 的本地 remote-tracking ref** 建分支，不触网
		//（ref 来自 `git branch -r`＝本地 refs/remotes/*），故与直切同属本地命令。
		return []string{"switch", "--track", ref}, gitExecLocalTimeout, ""
	case wire.GitOpSwitchCreate:
		// 新建并切到分支：`git switch -c <b>`（从当前 HEAD 派生，非破坏性——
		// 不动历史 / 不丢改动 / 撞已存在分支即失败）。由 daemon 在 agent sandbox **之外**直执行：
		// codex workspace-write sandbox 把 `.git` 碾成只读，agent 自己 `git checkout -b` 必撞审批
		// 升级 → guardian auto-review 90s 审查超时；此路让 agent 全程不写 `.git`（现场根因收敛）。
		b := strings.TrimSpace(branch)
		if b == "" || strings.HasPrefix(b, "-") { // `-` 起头一票否决（同 switch，防被当选项解析）
			return nil, 0, wire.GitExecRefusedWhitelist
		}
		// 名字形状校验（只读）：git check-ref-format --branch <b>——非法 ref 形状（含 `..`、空格、
		// 控制字符等）在下发写命令前拒掉，b 恒作纯位置参数、不进命令字符串拼接。
		refCtx, refCancel := context.WithTimeout(context.Background(), gitExecCleanTimeout)
		defer refCancel()
		if _, err := run(refCtx, ws, "check-ref-format", "--branch", b); err != nil {
			return nil, 0, wire.GitExecRefusedWhitelist
		}
		// 撞名闸（只读本地分支表）：已存在的分支不可经「新建」路径静默切过去（语义混淆 + 防
		// `switch -c` 的模糊报错甩屏）；已存在分支走既有 switch op。
		bCtx, bCancel := context.WithTimeout(context.Background(), gitExecCleanTimeout)
		defer bCancel()
		branches, err := collectLocalBranches(bCtx, ws, run)
		if err != nil || containsExact(branches, b) {
			return nil, 0, wire.GitExecRefusedWhitelist
		}
		// 远端撞名闸：远端已存在同名分支时**拒绝**新建。
		// `switch -c` 从当前 HEAD 派生，会静默造出一条与 origin/<b> 毫无历史关系的同名空壳分支——
		// 否则用户以为已切到远端同名分支，实际会在当前 HEAD 的派生分支上工作。
		// daemon 也必须拒绝，以覆盖旧网页和其它调用方。
		// 切换远端已有分支使用 switch 操作的 --track 路径。
		rCtx, rCancel := context.WithTimeout(context.Background(), gitExecCleanTimeout)
		defer rCancel()
		remotes, rErr := collectRemoteBranches(rCtx, ws, run)
		if rErr != nil {
			return nil, 0, wire.GitExecRefusedWhitelist // 采不到远端表 → 无法确证不撞名 → 宁拒不误
		}
		if _, hit := resolveRemoteTrackingRef(b, remotes); hit {
			return nil, 0, wire.GitExecRefusedWhitelist
		}
		return []string{"switch", "-c", b}, gitExecLocalTimeout, "" // b 作单一 argv 参数
	default:
		return nil, 0, wire.GitExecRefusedWhitelist
	}
}

// resolveRemoteTrackingRef 把本地分支名 b（如 `release/v0.6.3`）解析为唯一的远端跟踪 ref
// （如 `origin/release/v0.6.3`）。remotes 是 collectRemoteBranches 的输出（已剔 `<remote>/HEAD`）。
//
// 匹配规则：远端 ref 去掉首段 remote 名后与 b 精确相等。歧义处置：
//   - 多个 remote 都有同名分支（origin/x + upstream/x）→ 优先 `origin/`（约定俗成的默认远端）；
//   - 无 origin 且多个 remote 命中 → **拒**（ok=false）。切哪个 remote 属非机械决策，猜错会让用户
//     在错误的上游分支上工作——宁拒不误，交 agent 或用户显式指定。
//
// 防御纵深：`-` 起头的 ref 一票否决（不依赖 collectRemoteBranches 已在源头剔除——本函数是纯函数、
// 可被别处调用，守卫须自洽）。远端名可 `-` 起头（`git remote add -- -evil <url>` 实测成功），
// 拼出的 `-evil/foo` 作 argv 会被 git 当选项串解析。同 gitexec 对用户传入分支名的既有一票否决。
func resolveRemoteTrackingRef(b string, remotes []string) (ref string, ok bool) {
	var hits []string
	for _, r := range remotes {
		if strings.HasPrefix(r, "-") {
			continue
		}
		_, rest, cut := strings.Cut(r, "/")
		if cut && rest == b {
			hits = append(hits, r)
		}
	}
	switch len(hits) {
	case 0:
		return "", false
	case 1:
		return hits[0], true
	default:
		for _, h := range hits {
			if strings.HasPrefix(h, "origin/") {
				return h, true
			}
		}
		return "", false // 多 remote 命中且无 origin → 歧义，拒
	}
}

// gitSyncDivergedMarkers 是 pull --ff-only 非快进 / push 非快进被拒的 git 输出小写子串标记。
// 命中即判 diverged：本地与上游分叉、快进不可，需在终端 rebase 整合——绝不把 git `hint:` 原文甩屏
// （治本次「操作失败：… (fetch first) … Updates were rejected …」裸报错）。
var gitSyncDivergedMarkers = []string{
	"not possible to fast-forward", // git pull --ff-only 分叉：fatal: Not possible to fast-forward, aborting.
	"non-fast-forward",             // push 被拒
	"fetch first",                  // push 被拒（远端领先，本次现场）
	"failed to push some refs",     // push 被拒
	"updates were rejected",        // push 被拒
	"! [rejected]",                 // push 被拒（ref 级前缀）
}

// isGitDiverged 判定 git 错误是否属「快进受阻（分叉 / 远端领先）」——sync 内 pull / push 命中即转
// 结构化 refused=diverged 交终端，不透传原始 stderr。仅读文本、不改错误链。
func isGitDiverged(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, m := range gitSyncDivergedMarkers {
		if strings.Contains(msg, m) {
			return true
		}
	}
	return false
}

// gitSyncFlow 执行复合「真·一键同步」（增 --prune）：pull-first 序——
//
//	git pull --ff-only --prune（= fetch+prune + 快进）→ git push → 重采同步数
//
// 相较旧「web 用陈旧 behind 计数猜单向 pull/push」，先拉后推从根上消除「远端领先时裸 push 被非快进拒」；
// 分叉（pull 非 ff）/ pull→push 间远端又动的 push race 非快进 → 一律结构化 refused=diverged 交终端 rebase，
// **绝不透传 git hint 原文**。调用前置：req.Op==sync 且干净门已过、ws 已解析。
func gitSyncFlow(resp wire.GitExecResponse, ws string, run gitRunner) wire.GitExecResponse {
	// ① pull --ff-only --prune：完成 fetch + 快进 + 清理陈旧 remote-tracking 引用。
	//    分叉（非 ff）→ diverged；超时 → timeout；其余 → 人读错因。
	//
	// 增 --prune（传导给内层 fetch）。**外部需求单 R5 原述「sync 不 fetch
	//    全量远端」不准确**，此处按实测修正：默认 refspec `+refs/heads/*:refs/remotes/origin/*` 下
	//    pull 本就拉全部远端分支、更新所有 refs/remotes/origin/*——「远端分支不显示」的真凶自始至终
	//    是 R1（daemon 压根没采），不是没 fetch。故 R5 的真实增量只有 prune 一项：pull 默认不 prune
	//    （fetch.prune 默认 false），远端已删的分支会在列表里长期阴魂不散。
	//
	//    刻意**不**前置独立 `git fetch --prune`：那会让每次同步打两次网络往返（fetch 一次 + pull
	//    内层再 fetch 一次），纯浪费；而其唯一独有收益「无 upstream 时也刷新远端引用」已被 web 侧
	//    canSync 的 hasUpstream 门挡掉，属死代码。分叉场景两者等价（pull 先 fetch 后 merge，
	//    merge 失败时 refs 已刷新）。
	pullCtx, pullCancel := context.WithTimeout(context.Background(), gitSyncNetTimeout)
	defer pullCancel()
	if _, err := run(pullCtx, ws, "pull", "--ff-only", "--prune"); err != nil {
		switch {
		case pullCtx.Err() != nil:
			resp.Refused = wire.GitExecRefusedTimeout
		case isGitDiverged(err):
			resp.Refused = wire.GitExecRefusedDiverged // 分叉：ff 不可，交终端 rebase（不再 push）
		default:
			resp.Error = "git 同步失败：" + err.Error()
		}
		return resp
	}

	// ② push：把本地领先提交推上去（无本地领先 → git 报 Everything up-to-date、exit 0，视作成功）。
	//    pull→push 间远端又动的 push race 非快进 → 同判 diverged。
	pushCtx, pushCancel := context.WithTimeout(context.Background(), gitSyncNetTimeout)
	defer pushCancel()
	if _, err := run(pushCtx, ws, "push"); err != nil {
		switch {
		case pushCtx.Err() != nil:
			resp.Refused = wire.GitExecRefusedTimeout
		case isGitDiverged(err):
			resp.Refused = wire.GitExecRefusedDiverged
		default:
			resp.Error = "git 同步失败：" + err.Error()
		}
		return resp
	}
	resp.Ok = true

	// ③ 重采 ahead/behind（成功后 web 直接反映归零）；采不到不算失败（同步已成功）。
	reCtx, reCancel := context.WithTimeout(context.Background(), gitExecCleanTimeout)
	defer reCancel()
	if out, err := run(reCtx, ws, "status", "--porcelain=v2", "--branch"); err == nil {
		var s wire.GitStatusResponse
		parsePorcelainV2(out, &s)
		resp.Ahead = s.Ahead
		resp.Behind = s.Behind
	}
	return resp
}

// containsExact 精确匹配（分支名白名单校验：不做前缀/模糊，防越权切到近似名分支）。
func containsExact(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
