package daemon

import (
	"context"
	"sync"
	"time"
)

// ── OpenCode 的启动入口（统一）──────────────────────────────────────────────────────────
//
// 2.x 下，云鸢发起的**每一次** opencode 调用都必须带 `--standalone`，否则客户端会拉起一个把整份
// 环境（含会话密钥）带进去的常驻服务（opencode_features.go 顶注、实测 E21）。这类遗漏最难发现：
// 一处没带，用户机器上就多一个长期存活、持有旧会话密钥的后台进程，谁也不报错。
//
// 所以所有拼 opencode 命令行的地方只经 opencodeArgv：站点是枚举常量，登记表 opencodeLaunchSites
// 写明每个站点住在哪个函数里。opencode_launch_test.go 用 go/parser 扫描整个包，登记表与源码双向
// 对账——以后新增一个起 opencode 的位置没登记就变红。

// opencodeSite 标识一个「起 opencode 进程」的调用点。
type opencodeSite string

const (
	// 交互 TUI：新建与重挂都经 spawnPTYSession，但语义不同（重挂带 --session），分开登记。
	opencodeSiteTTYStart  opencodeSite = "tty-start"
	opencodeSiteTTYResume opencodeSite = "tty-resume"
	// 一次性非交互调用（行动执行体、领队、route 分类）。
	opencodeSiteRun opencodeSite = "headless-run"
	// 权限预检：1.x 用 `debug config`；2.x 的 `debug config` 没有 --standalone，改读 /api/config。
	opencodeSitePreflight opencodeSite = "permission-preflight"
	// 起会话后按 cwd 回扫 resumeKey（`session list`）：2.x 改取插件事件里的 sessionID，不再跑。
	opencodeSiteSessionList   opencodeSite = "resume-session-list"
	opencodeSiteSessionExport opencodeSite = "conversation-session-export"
	// 登录检查（agentsayhi）。
	opencodeSiteSayHi opencodeSite = "login-sayhi"
	// 可选模型清单。
	opencodeSiteModels opencodeSite = "models"
	// 按模型读思考深度矩阵（`api --standalone GET /api/model`）：2.x 才有；1.x 不执行。
	opencodeSiteModelEfforts opencodeSite = "model-efforts"
	// --help / --version：不起服务，不需要 --standalone。
	opencodeSiteProbe opencodeSite = "probe"
)

// opencodeArgv 把「1.x 现行 argv」(tail) 翻成该站点在给定判定下应当使用的 argv。
// ok=false 表示这个站点在该判定下**不应执行**（拒绝起 / 2.x 不适用 / 1.x 没有这个命令）；
// 调用方必须据此跳过或如实失败，不得自行回落到不带 --standalone 的写法。
//
// 1.x（Standalone=no）：除 api 外原样返回 tail，argv 逐字不变。
func opencodeArgv(site opencodeSite, f opencodeFeatures, tail ...string) (argv []string, ok bool) {
	if site == opencodeSiteProbe {
		return append([]string(nil), tail...), true
	}
	switch f.Standalone {
	case opencodeStandaloneYes:
		return opencodeArgv2(site, tail)
	case opencodeStandaloneNo:
		return append([]string(nil), tail...), true
	default:
		return nil, false
	}
}

func opencodeArgv2(site opencodeSite, tail []string) ([]string, bool) {
	switch site {
	case opencodeSiteTTYStart, opencodeSiteTTYResume:
		// 全局 flag 须在 --session 等之前。TUI 与 run 都认进程 cwd（E25），不加目录位置参数。
		return append([]string{"--standalone"}, tail...), true
	case opencodeSiteRun, opencodeSiteSayHi:
		return insertAfterSubcommand(tail, "run", "--standalone")
	case opencodeSiteModels:
		return insertAfterSubcommand(tail, "models", "--standalone")
	case opencodeSiteModelEfforts:
		return insertAfterSubcommand(tail, "api", "--standalone")
	case opencodeSitePreflight:
		// `debug config` 在 2.x 没有 --standalone（E37），改读配置来源数组（E36）。
		return []string{"api", "--standalone", "GET", "/api/config"}, true
	case opencodeSiteSessionExport:
		return append(append([]string(nil), tail...), "--standalone"), true
	case opencodeSiteSessionList:
		return nil, false
	}
	return nil, false
}

// insertAfterSubcommand 在 tail 里第一个等于 sub 的位置之后插入 flag。找不到子命令说明 argv 形态与
// 预期不符——不猜位置，直接 ok=false（宁可当场暴露，也不把 flag 放到顶层让 opencode 打印 usage）。
func insertAfterSubcommand(tail []string, sub, flag string) ([]string, bool) {
	for i, arg := range tail {
		if arg == sub {
			out := make([]string, 0, len(tail)+1)
			out = append(out, tail[:i+1]...)
			out = append(out, flag)
			out = append(out, tail[i+1:]...)
			return out, true
		}
	}
	return nil, false
}

// ── 启动间隔 ─────────────────────────────────────────────────────────────────────────────
//
// 2.x 的每个 `--standalone` 进程各自拉起一个服务，它们共用同一份本机数据库。两个服务在同一瞬间启动，
// 会在建库/迁移那一刻互相争锁，后到的那个报 `database is locked` 退出，界面只剩
// 「Standalone server exited before reporting readiness」（2026-10-24 macOS 实测：同时起两个，
// 6 次里 2 次失败；错开 1 秒起，8 次 0 次失败）。
//
// 所以云鸢自己发起的 2.x 启动，彼此之间至少隔 opencodeStartSpacing。这只管**本 daemon 内**的启动；
// 用户自己手敲的 OpenCode、或另一台 daemon 同时起，云鸢管不到。

var opencodeStartSpacing = 2 * time.Second

// opencodeServerNotReady 是 2.x 的服务起不来时 CLI 自己打的那一句（实测原文）。
const opencodeServerNotReady = "Standalone server exited before reporting readiness"

type opencodeStartGateT struct {
	mu   sync.Mutex
	last time.Time
}

var opencodeStartGate = &opencodeStartGateT{}

// wait 阻塞到距上一次 2.x 启动满 opencodeStartSpacing，并把「现在」记为新的上一次。
// 只在 2.x（Standalone=yes）调用；ctx 取消即返回其错误，不占用名额。
func (g *opencodeStartGateT) wait(ctx context.Context, f opencodeFeatures) error {
	if !f.usesStandalone() {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if d := opencodeStartSpacing - time.Since(g.last); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	g.last = time.Now()
	return nil
}
