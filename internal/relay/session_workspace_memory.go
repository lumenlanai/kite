package relay

import (
	"context"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/gitremote"
	"github.com/lumenlanai/kite/wire"
)

// sessionWorkspaceMemoryTimeout 是起会话时顺手记一笔项目的时间上限。
// 整段记忆处理异步执行，包含可能穿透缓存的归属校验；记不上就放弃，不能拖住开会话。
const sessionWorkspaceMemoryTimeout = 5 * time.Second

// rememberSessionWorkspace 在一个会话成功登记之后，把它的工作目录记成账号的项目（C32）。
//
// 此前「代码项目」表只有两个写入口——智能体主动调「记住工作目录」、行动派发时解析目录——
// 平常开会话（网页、MCP、行动，任何入口）一概不写，新建页的项目下拉于是永远是空的。
// 这里在三条入口共同经过的唯一落点补上，三条入口一视同仁。
//
// 口径（每一条都有对应用例）：
//   - remote 只认 daemon 随 session.started 上报的原样地址，不按路径、目录名去猜；
//     拿不到 remote（不是 git 仓、没有 origin、旧 daemon 不报、地址里嵌着凭据）就**不记**：
//     UpsertByFingerprint 对空指纹是「每次新建」，非 git 目录每开一次会话就多一个项目；
//     而按（机器, 路径）给空 remote 的目录另立项目，会把家目录、临时目录都推进项目下拉里。
//   - 同一个（账号, 机器, 路径）重复开会话：项目按指纹认亲、目录行按（账号, 机器, 路径）幂等，
//     只推进「最近使用」，不新建。
//   - 项目记在会话发起人名下，且这台电脑必须是发起人自己的：共享电脑上别人开的会话，
//     不往机主（或发起人）的项目里塞一个对方并不拥有的目录。
//   - 行动执行体（worker）跑在 relay 分配的临时工作树里，不是用户选的目录，不记。
//   - 记不上只记一行日志，绝不影响开会话。
func (a *App) rememberSessionWorkspace(ctx context.Context, machineID string, ev wire.SessionStarted) {
	// The frame/inbox context ends when registration returns. Keep values while
	// detaching all memory I/O, including a cold owner-cache lookup, from that path.
	go a.persistSessionWorkspace(context.WithoutCancel(ctx), machineID, ev)
}

// persistSessionWorkspace keeps the existing eligibility and idempotent upserts.
// Only the asynchronous entry above is called by session registration.
func (a *App) persistSessionWorkspace(ctx context.Context, machineID string, ev wire.SessionStarted) {
	if a.codeProjects == nil || a.authn == nil || ev.ActionRole == wire.ActionRoleWorker {
		return
	}
	remote := strings.TrimSpace(ev.WorkspaceRemote)
	// 嵌着凭据的地址不记进账号（daemon 侧已拦，这里是第二道）。
	if remote == "" || NormalizeGitRemote(remote) == "" || gitremote.CarriesCredentials(remote) {
		return
	}
	path, _, ok := cleanWorkspacePathKeepingCase(ev.Workspace)
	if !ok {
		return
	}
	sess, found := a.sessions.Get(ev.SessionID)
	if !found {
		return
	}
	owner := a.ownerOfSession(sess)
	if owner == "" {
		return
	}
	if _, owned := a.machineBelongsTo(owner, machineID); !owned {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, sessionWorkspaceMemoryTimeout)
	defer cancel()
	if projectID := a.rememberResolvedWorkspace(ctx, owner, "", machineID, path, remote); projectID == "" {
		a.log.Warn("relay: 开会话时没能把工作目录记成项目，不影响会话",
			zap.String("machine", machineID), zap.String("session", ev.SessionID))
	}
}
