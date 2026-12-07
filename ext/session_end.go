package ext

import "context"

// SessionEndObserver 是 SessionObserver 的可选补充：会话进入终态后，核心按登记顺序通知实现了它的观察者。
// 核心按类型断言探测，没实现就跳过。
type SessionEndObserver interface {
	SecretOnSessionEnded(machineID, sessionID string)
}

type SessionLifecycleObserver interface {
	SessionEndObserver
	EmitOps(string, map[string]any)
	NoteCloudMachineOnline(context.Context, string, string)
	ScheduleCloudMachineOffline(string)
	AppRunMachinePresence(string, bool)
	SecretOnDaemonConnected(string)
}
