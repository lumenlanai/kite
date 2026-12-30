package relay

import (
	"sync"

	"github.com/lumenlanai/kite/relay/schedule"
)

type scheduleRegistration struct {
	lane  string
	build func(*App) (schedule.Spec, schedule.RunFunc)
	group func(*App, *schedule.Scheduler)
}

var scheduleRegistry struct {
	sync.Mutex
	items []scheduleRegistration
}

func registerSchedule(lane string, build func(*App) (schedule.Spec, schedule.RunFunc)) {
	if lane == "" || build == nil {
		panic("relay: invalid schedule registration")
	}
	scheduleRegistry.Lock()
	defer scheduleRegistry.Unlock()
	scheduleRegistry.items = append(scheduleRegistry.items, scheduleRegistration{lane: lane, build: build})
}
func registerScheduleBound(lane string, build func(*App) (schedule.Spec, schedule.RunFunc), bind func(*App, *schedule.Handle)) {
	if build == nil {
		panic("relay: invalid schedule builder")
	}
	registerSchedule(lane, func(a *App) (schedule.Spec, schedule.RunFunc) {
		spec, run := build(a)
		if bind != nil {
			a.scheduleBinders[spec.Name] = bind
		}
		return spec, run
	})
}

// Groups bridge existing multi-spec registrations and bind Runtime/Ledger
// constructors to the active scheduler before startup verification.
func registerScheduleGroup(lane string, group func(*App, *schedule.Scheduler)) {
	scheduleRegistry.Lock()
	defer scheduleRegistry.Unlock()
	scheduleRegistry.items = append(scheduleRegistry.items, scheduleRegistration{lane: lane, group: group})
}
func newRelaySchedule(a *App, leader func() bool) *schedule.Scheduler {
	s := schedule.New(leader)
	a.scheduleLanes = make(map[string]string)
	a.scheduleBinders = make(map[string]func(*App, *schedule.Handle))
	scheduleRegistry.Lock()
	items := append([]scheduleRegistration(nil), scheduleRegistry.items...)
	scheduleRegistry.Unlock()
	for _, item := range items {
		if item.group != nil {
			item.group(a, s)
		} else {
			spec, run := item.build(a)
			if spec.Name == "gr.bots.tick" && !a.botsEnabled() {
				delete(a.scheduleBinders, spec.Name)
				continue
			}
			h, err := s.Register(spec, run)
			if err != nil {
				panic(err)
			}
			if bind := a.scheduleBinders[spec.Name]; bind != nil {
				bind(a, h)
			}
		}
		for _, view := range s.Snapshot() {
			if _, ok := a.scheduleLanes[view.Name]; !ok {
				a.scheduleLanes[view.Name] = item.lane
			}
		}
	}
	for _, item := range a.pluginHooks.scheduleGroups {
		if err := item.group(s); err != nil {
			panic(err)
		}
		for _, view := range s.Snapshot() {
			if _, ok := a.scheduleLanes[view.Name]; !ok {
				a.scheduleLanes[view.Name] = item.lane
			}
		}
	}
	installed := make(map[string]bool, len(a.plugins))
	for _, p := range a.plugins {
		installed[p.Name()] = true
	}
	if err := a.cache.VerifyForPlugins(installed); err != nil {
		panic(err)
	}
	return s
}
