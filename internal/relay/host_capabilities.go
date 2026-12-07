package relay

import (
	"context"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/schedule"
)

var (
	_ cache.RegistryHost      = (*App)(nil)
	_ schedule.GroupHost      = (*App)(nil)
	_ ext.HostCacheCrosscuts  = (*App)(nil)
	_ ext.HostShutdownNotices = (*App)(nil)
)

type hostScheduleGroup struct {
	lane  string
	group func(*schedule.Scheduler) error
}

// hostPluginHooks 收着插件登记进来的组与参与点；只在装配期写，之后只读。
type hostPluginHooks struct {
	scheduleGroups []hostScheduleGroup
	accountWrites  []func(ctx context.Context, owner string, fn func(context.Context) error) error
	machinesPurges []func()
	shutdown       []func()
}

func (a *App) CacheRegistry() *cache.Registry { return a.cache }

func (a *App) ExternalRegistrySB() *cache.Registry { return a.ensureExternalRegistrySB() }

func (a *App) BindExternalQuotaSB(registry *cache.Registry) {
	a.actionQuotaReqs.BindExternalSB(registry)
}

func (a *App) ForgetExternalOwnerSB(owner string) { a.actionQuotaReqs.forgetOwnerSB(owner) }

func (a *App) SetBackgroundJobsSB(storage, stream func() []schedule.Job) {
	a.storageJobSource, a.streamJobSource = storage, stream
}

func (a *App) AddControlJob(job func(schedule.Budget) schedule.Job) {
	a.controlJobExtensions = append(a.controlJobExtensions, job)
}

func (a *App) SetSecretJobs(cleanup func(schedule.Budget, schedule.Budget) []schedule.Job, retry func(schedule.Budget) schedule.Job) {
	a.requestCleanupJobs, a.requestRetryJob = cleanup, retry
}

func (a *App) StartSecretJobs(ctx context.Context, names ...string) { a.startSAJobs(ctx, names...) }

func (a *App) ScheduleGroup(lane string, group func(*schedule.Scheduler) error) {
	a.pluginHooks.scheduleGroups = append(a.pluginHooks.scheduleGroups, hostScheduleGroup{lane, group})
}

func (a *App) WrapAccountWrite(scope func(ctx context.Context, owner string, fn func(context.Context) error) error) {
	a.pluginHooks.accountWrites = append(a.pluginHooks.accountWrites, scope)
}

func (a *App) OnMachinesPurge(fn func()) {
	a.pluginHooks.machinesPurges = append(a.pluginHooks.machinesPurges, fn)
}

func (a *App) RegisterOnShutdown(fn func()) {
	a.pluginHooks.shutdown = append(a.pluginHooks.shutdown, fn)
}
