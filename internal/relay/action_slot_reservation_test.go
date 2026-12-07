package relay

import (
	"time"
)

// 行动级并发预留与「等待名额」。
//
// 在此之前资源认领的主体是「某工单的某次尝试」：逐单现场竞争、谁先到谁占。一场行动跑五个节点
// 就是五次各自为战的抢名额，中途被另一场行动插进来占掉，这一场就断在半路。
//
// 而拿不到名额时既不是失败也不是重试——工单静默留在队列里、项目状态一动不动，
// 界面上仍显示「进行中」：用户以为在跑、实际早停了。

func reservationTestProject(id string, slots int) ActionProject {
	now := time.Now().UTC()
	return ActionProject{
		ID: id, Owner: "alice", Title: "T", Objective: "O",
		OrchestratorSnapshot: ActionOrchestratorSnapshot{
			MachineID: "M-lead", Agent: "codex", Workspace: "/w",
		},
		LimitsSnapshot: OrchestratorLimits{
			MaxParallelWorkers: slots, MaxAttemptsPerWorkOrder: 2, MaxDelegationDepth: 1,
		},
		State: ActionProjectRunning, CreatedAt: now, UpdatedAt: now,
	}
}
