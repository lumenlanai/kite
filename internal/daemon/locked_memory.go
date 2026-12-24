package daemon

import "github.com/lumenlanai/kite/kit/secretmem"

// 容器常常只允许锁定很少的内存，装不下两块默认大小的池时改用小档。
const (
	smallGuardPoolBytes   = 32 * 1024
	smallRuntimePoolBytes = 16 * 1024
	smallGuardExactMax    = 64 // 更长的值只在池里留开头，票据才放得进小池
)

// lockedMemoryPlan 是本进程两块锁页池（出口守卫、运行时密钥）的规格。
type lockedMemoryPlan struct {
	GuardBytes, RuntimeBytes int
	GuardExactMax            int // 0 = 沿用默认
	SecretDelivery           bool
}

// planLockedMemory 只在容器里按锁页软限额选档；小档不开放密钥交付，免得交付的值挤掉换票空间。
func planLockedMemory(containerMode bool, softLimit uint64) lockedMemoryPlan {
	if containerMode && softLimit < secretmem.DaemonPoolSize+runtimeKeyPoolSize {
		return lockedMemoryPlan{GuardBytes: smallGuardPoolBytes, RuntimeBytes: smallRuntimePoolBytes, GuardExactMax: smallGuardExactMax}
	}
	return lockedMemoryPlan{GuardBytes: secretmem.DaemonPoolSize, RuntimeBytes: runtimeKeyPoolSize, SecretDelivery: true}
}
