package relay

import (
	"context"
	"sync"
)

type loopPhase string
type loopRegistration struct {
	lane, name string
	phase      loopPhase
	start      func(context.Context, *App)
}

var loopRegistry struct {
	sync.Mutex
	items []loopRegistration
}

func registerLoop(lane, name string, phase loopPhase, start func(context.Context, *App)) {
	if lane == "" || name == "" || phase == "" || start == nil {
		panic("relay: invalid loop registration")
	}
	loopRegistry.Lock()
	defer loopRegistry.Unlock()
	for _, item := range loopRegistry.items {
		if item.name == name {
			panic("relay: duplicate loop " + name)
		}
	}
	loopRegistry.items = append(loopRegistry.items, loopRegistration{lane, name, phase, start})
}
func (a *App) startLoops(ctx context.Context, phase loopPhase) {
	loopRegistry.Lock()
	items := append([]loopRegistration(nil), loopRegistry.items...)
	loopRegistry.Unlock()
	// 插件登记的循环在组装时并进这个 App（pluginLoopRegistrations），与核心表同一相位一起起。
	items = append(items, a.pluginLoops...)
	for _, item := range items {
		if item.phase == phase {
			go item.start(ctx, a)
		}
	}
}
