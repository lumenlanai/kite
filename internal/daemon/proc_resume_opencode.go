package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// ── opencode resume 回扫────────────────────────────────────────────────
//
// 与 codex 同属「启动不可指定 session id」一类：key 只能在会话起好后回扫。但**实现路数完全不同**，
// 且仓库既有文档指定的方案经实测**不成立**：
//
// OpenCode 将会话存入本地数据库，
// opencode 把会话存进 **SQLite**（~/.local/share/opencode/opencode.db 的 session/message/part 表），
// **没有 jsonl 可供文件式回扫**——codex 那套 WalkDir + 文件名正则 + 读 jsonl 头的范式对它完全不适用。
//
// 本实现改走 **opencode 自己的官方 CLI**（`opencode session list --format json`），而非直读其 SQLite：
//   - 零新依赖：读 SQLite 需引入纯 Go 驱动（实测 modernc.org/sqlite 让 daemon 从 16M 涨到 21M，+31%），
//     而 daemon 走 Release 二进制分发 + autoupdate 下载，这个体积代价对**单个 vendor 的 resume** 不划算；
//   - 契约更稳：DB schema 是 opencode 的**实现细节**（随时可变），CLI 是其**公开契约**；
//   - 合仓库惯例：「协议 / 第三方 CLI 核正 = 装真实 CLI 对照实际协议」。
//
// 实测核实的真实契约（opencode 1.17.20，隔离 XDG_DATA_HOME + fixture 会话取得，未碰用户真实数据）：
//
//	$ opencode session list --format json -n 3      # cwd = 目标工作区
//	[
//	  {
//	    "id": "ses_real001",
//	    "title": "修复 Git 卡远端分支",
//	    "updated": 1700000100000,      // 毫秒时间戳
//	    "created": 1700000000000,      // 毫秒时间戳
//	    "projectId": "92f00ec4edf57282f9da74821bf7b06796f8940d",
//	    "directory": "/home/you/Projects/kite"
//	  }
//	]
//
// 关键性质（均已实测）：
//   - **按当前 project 过滤**：project 由 **cwd** 派生（id = worktree 路径哈希）。故以 workspace 为 cwd
//     执行，天然只列该工作区的会话——workspace 硬校验白送。`directory` 字段再做一次显式核对（双保险）。
//   - `-n` 限量；`--format json` 稳定机读；**不需要登录**（只读本地库）。
//   - resume 侧 `-s, --session <id>`（"session id to continue"）在 1.17.20 确实存在，且有
//     `--no-replay`（"disable mini session history replay **on resume**"）反证 resume 会重放历史。

// opencodeSessionListTimeout —— 回扫子命令预算：只读本地 SQLite，本地快；给宽余量防冷启动慢。
const opencodeSessionListTimeout = 8 * time.Second

// opencodeSessionListMax —— 只取最近 N 条：回扫只关心「本会话 spawn 之后新建的那条」，
// 拉全量既慢又无益（重度用户可有上千条）。
const opencodeSessionListMax = 20

// opencodeSession 是 `opencode session list --format json` 的单条记录（字段名经实测核实，见上）。
type opencodeSession struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Updated   int64  `json:"updated"`   // 毫秒
	Created   int64  `json:"created"`   // 毫秒
	ProjectID string `json:"projectId"` // 由 cwd 派生
	Directory string `json:"directory"`
}

// opencodeRunner 抽出以便单测注入（生产为真 opencode 子进程）。
type opencodeRunner func(ctx context.Context, workdir string, args ...string) (string, error)

// runOpencodeCmd 在 workdir 下跑 opencode 子命令（固定 argv、经无窗口工厂、超时可控）。
// 调用方用 AgentSpecFor 解析可执行文件路径，使探测与启动采用同一规则，
// 包括安装在服务 PATH 之外的 CLI。
func runOpencodeCmd(bin string) opencodeRunner {
	return func(ctx context.Context, workdir string, args ...string) (string, error) {
		cmd := newSysCmd(ctx, bin, args...)
		cmd.Dir = workdir // ← project 由 cwd 派生：这一行就是 workspace 过滤
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			if msg := strings.TrimSpace(stderr.String()); msg != "" {
				return stdout.String(), &opencodeCmdError{msg: msg, err: err}
			}
			return stdout.String(), err
		}
		return stdout.String(), nil
	}
}

type opencodeCmdError struct {
	msg string
	err error
}

func (e *opencodeCmdError) Error() string { return e.msg + ": " + e.err.Error() }
func (e *opencodeCmdError) Unwrap() error { return e.err }

// opencodeLatestSessionID 回扫 workspace 下「after 之后新建」的最新 opencode 会话 id；无命中回空。
//
// 硬校验（与 Codex 精确身份绑定同取向：**宁漏不误归**）：
//   - after 时间下界：只认 created 严格晚于本会话 spawn 的记录——防误认用户在同一工作区的历史会话；
//   - directory 必须等于 workspace：cwd 过滤之上再显式核一次（防 opencode 未来放宽 project 归属）；
//   - workspace 空 / after 零值 → 直接放弃（无从校验就不猜）。
func opencodeLatestSessionID(ctx context.Context, run opencodeRunner, after time.Time, workspace string) string {
	ws := strings.TrimSpace(workspace)
	if ws == "" || after.IsZero() || run == nil {
		return ""
	}
	out, err := run(ctx, ws, "session", "list", "--format", "json", "-n", strconv.Itoa(opencodeSessionListMax))
	if err != nil {
		return "" // 未装 / 旧版无该子命令 / 超时 → 诚实放弃（按钮保持灰，不冒充）
	}
	var list []opencodeSession
	if json.Unmarshal([]byte(strings.TrimSpace(out)), &list) != nil {
		return "" // 契约变了（换格式/换字段）→ 诚实放弃，绝不瞎猜
	}
	afterMS := after.UnixMilli()
	best := ""
	var bestCreated int64
	for _, s := range list {
		if s.ID == "" || s.Created <= afterMS {
			continue // 时间下界：不认本会话 spawn 之前就存在的会话
		}
		if strings.TrimSpace(s.Directory) != ws {
			continue // workspace 硬校验：不误归同机他工作区的会话
		}
		if s.Created > bestCreated {
			best, bestCreated = s.ID, s.Created
		}
	}
	return best
}
