package relay

import (
	"strings"
	"time"
)

// hnCoordinatorRunning：成员指向的协理路此刻有没有在跑的对话。没有就拒绝派发（也拒绝把成员挂到一个没人在跑的协理名下），
// 否则它的提醒会挂在一个不存在的接收者名下，主持永远看不到。
func (a *App) hnCoordinatorRunning(t AgentTask, coordinator string) error {
	coordinator = strings.TrimSpace(coordinator)
	if coordinator == "" {
		return nil
	}
	now := time.Now()
	for _, s := range a.taskSessions(t.ID) {
		if s.TaskLane == coordinator && laneSessionActive(laneSessionState(s, now, a.laneReconnectGrace())) {
			return nil
		}
	}
	return hintedError{code: "lane_coordinator_not_running", hint: "先派出协理，或去掉协理、改为向主持汇报。"}
}
