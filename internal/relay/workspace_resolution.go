package relay

import (
	"context"
	"strings"
	"time"
)

// 工作区来源保留给历史工单；会话仍记录最近使用的工作目录。

// 工作区是**怎么来的**。它跟着工单走，界面与审计都读它。
const (
	// WorkspaceSourceCaller —— 调用方给死的绝对路径，云鸢一个字没动。
	WorkspaceSourceCaller = "caller"
	// WorkspaceSourceMemory —— 账号记忆里这个项目在这台机器上的工作树。
	WorkspaceSourceMemory = "memory"
	// WorkspaceSourceScan —— 现场扫目标机扫出来的。
	WorkspaceSourceScan = "scan"
	// WorkspaceSourceClone —— 目标机上本来没有，是这一次取过来的。
	WorkspaceSourceClone = "clone"
	// WorkspaceSourcePending —— 调用方只说了「哪个仓」，目录还没解析出来。
	//
	// 🔴 带着它的工单**一张都不许派出去**。工单上那个路径此刻只是账号默认目标里的占位，
	// 它多半不在目标机上；而万一它恰好在，派出去就是这一版要消灭的那件事本身——
	// 在另一个工作树里安静地干完活。派发口有一道守卫专门拦它。
	WorkspaceSourcePending = "pending"
)

func validWorkspaceSource(source string) bool {
	switch source {
	case "", WorkspaceSourceCaller, WorkspaceSourceMemory, WorkspaceSourceScan,
		WorkspaceSourceClone, WorkspaceSourcePending:
		return true
	default:
		return false
	}
}

// rememberResolvedWorkspace 把解析结果记一笔，并回填项目 id。
//
// 记不上不是失败：这一次的活照样能干，只是下一次还得再解析一遍。
func (a *App) rememberResolvedWorkspace(
	ctx context.Context,
	owner, projectID, machineID, workspace, remote string,
) string {
	now := time.Now().UTC()
	if strings.TrimSpace(projectID) == "" {
		project, err := a.resolveCodeProjectFor(ctx, owner, "", remote, "", workspace)
		if err != nil {
			return projectID
		}
		projectID = project.ID
	}
	if err := a.codeProjects.RememberWorkspace(ctx, CodeProjectWorkspace{
		Owner: owner, ProjectID: projectID, MachineID: machineID, Path: workspace,
		Remote: strings.TrimSpace(remote), LastUsedAt: &now,
	}); err != nil {
		a.log.Warn("relay: 解析出来的工作目录没记下来，下次还要再解析一遍")
		return projectID
	}
	// 这台机器上刚多了一个工作目录：派发那边记着的「这一步在这台机器上没有目录」就此过期。
	a.forgetNodeWorkspaceUnreachableOnMachine(machineID)
	return projectID
}
