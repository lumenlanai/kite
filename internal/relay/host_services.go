package relay

import (
	"context"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// *App 实现 ext.Host：每个方法只转调现有方法 / 字段，不加逻辑。插件在 Start 里拿到它。
var _ ext.Host = (*App)(nil)

func (a *App) Runtime() ext.Runtime       { return hostRuntime{a} }
func (a *App) Store() ext.Store           { return hostStore{} }
func (a *App) Audit() ext.Audit           { return hostAudit{a} }
func (a *App) Sessions() ext.Sessions     { return hostSessions{a} }
func (a *App) Machines() ext.Machines     { return hostMachines{a} }
func (a *App) Web() ext.Web               { return hostWeb{a} }
func (a *App) Notify() ext.Notify         { return hostNotify{a} }
func (a *App) Decisions() ext.Decisions   { return hostDecisions{a} }
func (a *App) Jobs() ext.Jobs             { return hostJobs{a} }
func (a *App) Blobs() ext.Blobs           { return hostBlobs{a} }
func (a *App) Agents() ext.Agents         { return hostAgents{a} }
func (a *App) Actions() ext.Actions       { return hostActions{a} }
func (a *App) Containers() ext.Containers { return hostContainers{a} }
func (a *App) Memory() ext.Memory         { return hostMemory{a} }
func (a *App) DB() ext.DB                 { return hostDB{a} }
func (a *App) Tools() ext.ToolHost        { return hostToolHost{a} }

type hostRuntime struct{ a *App }

func (hostRuntime) Version() string { return buildVersion }

func (h hostRuntime) Logger() *zap.Logger         { return h.a.log }
func (h hostRuntime) Background() context.Context { return h.a.backgroundParent() }
func (h hostRuntime) Env() ext.CoreEnv {
	env := coreEnv(h.a.cfg)
	env.GroupHumans = groupHumanPort{app: h.a}
	return env
}

func coreEnv(cfg *Config) ext.CoreEnv {
	return ext.CoreEnv{
		Edition:              cfg.Edition,
		Prod:                 cfg.IsProd(),
		WebAppBaseURL:        cfg.WebAppBaseURL,
		InstallBaseURL:       cfg.InstallBaseURL,
		DaemonVersion:        cfg.DaemonVersion,
		DaemonReleaseBase:    cfg.DaemonReleaseBase,
		ASR:                  cfg.ASRConfig(),
		IdentityConfig:       cfg.IdentityConfiguration(),
		ConnectApps:          cfg.ConnectApps,
		DatabaseConfigured:   cfg.DBDSN != "",
		EncryptionConfigured: cfg.EncryptionKey != "",
	}
}

type hostStore struct{}

func (hostStore) ReadOnceAny(ctx context.Context, table string, load func(context.Context) (any, error)) (any, error) {
	return readOnceCA1(ctx, table, load)
}

type hostAudit struct{ a *App }

func (h hostAudit) Log(e ext.AuditEntry)                        { h.a.audit.Log(e) }
func (h hostAudit) LogRequest(c *gin.Context, e ext.AuditEntry) { h.a.logAudit(c, e) }

func (h hostAudit) QueryChecked(q ext.AuditQuery) ([]ext.AuditEntry, error) {
	return queryAuditChecked(h.a.audit, q)
}
func (h hostAudit) QueryContext(ctx context.Context, q ext.AuditQuery) ([]ext.AuditEntry, error) {
	return queryAuditContext(ctx, h.a.audit, q)
}

type hostSessions struct{ a *App }

func (h hostSessions) VisibleTo(actor, sessionID string) bool {
	return h.a.sessionVisibleTo(actor, sessionID)
}
func (h hostSessions) AccessibleTo(actor, sessionID string) bool {
	return h.a.sessionAccessibleTo(actor, sessionID)
}
func (h hostSessions) LockLifecycle(sessionIDs ...string) func() {
	return h.a.lockSessionLifecycles(sessionIDs)
}

type hostMachines struct{ a *App }

func (h hostMachines) Owner(machineID string) (string, bool, error) {
	return lookupMachineOwner(h.a.authn, machineID)
}
func (h hostMachines) Owns(actor, machineID string) bool { return h.a.ownsMachine(actor, machineID) }
func (h hostMachines) Send(machineID string, f wire.Frame) bool {
	return h.a.routeToDaemon(machineID, f)
}
func (h hostMachines) Online(machineID string) bool { return h.a.hub.DaemonOnline(machineID) }
func (h hostMachines) BroadcastFleet()              { h.a.broadcastFleet() }
func (h hostMachines) LockLifecycle(machineIDs ...string) func() {
	return h.a.lockMachineLifecycles(machineIDs)
}

type hostWeb struct{ a *App }

func (h hostWeb) Broadcast(f wire.Frame, allow func(actor string) bool) {
	h.a.hub.BroadcastFiltered(f, allow)
}
func (h hostWeb) ResolveActor(c *gin.Context) (string, error) { return h.a.resolveWebActor(c) }
func (h hostWeb) IsUserSession(c *gin.Context) bool           { return h.a.isUserWebSession(c) }
func (h hostWeb) RequireOpPassword(c *gin.Context, actor string) bool {
	return h.a.requireOpPassword(c, actor)
}

type hostNotify struct{ a *App }

func (h hostNotify) Enabled() bool { return h.a.notifyEnabled() }
func (h hostNotify) RefreshUnread(ctx context.Context, accountID string) {
	h.a.RefreshUnread(ctx, accountID)
}

type hostDecisions struct{ a *App }

func (h hostDecisions) User(c *gin.Context, scope string) bool { return h.a.decisionUser(c, scope) }

type hostJobs struct{ a *App }

func (h hostJobs) Start(ctx context.Context, name string, wake <-chan struct{}) {
	h.a.startSBJob(ctx, name, wake)
}
func (h hostJobs) Kick(name string) { h.a.kickSB(name) }

type hostBlobs struct{ a *App }

func (h hostBlobs) TrafficSourcesInWindow(ctx context.Context, owner string, start, end time.Time, inScope func(string) bool) (ext.TrafficSourcesView, error) {
	return h.a.trafficSourcesInWindow(ctx, owner, start, end, inScope)
}

func (h hostBlobs) TrafficSourceName(owner string, row ext.TrafficUsageRow) ext.TrafficSourceView {
	return h.a.trafficSourceNamer(owner)(row)
}

func (h hostBlobs) PurgeAppRunToken(owner, id string) {
	h.a.appRuns.purgeAppRunToken(owner, id)
}

func (hostBlobs) UserKey(owner string) string { return archiveUserID(owner) }

type hostAgents struct{ a *App }

func (h hostAgents) Locale(actor string) string { return string(h.a.accountAgentLocale(actor)) }
func (h hostAgents) MachineAllowed(cred ext.AgentCaller, machineID string) bool {
	return h.a.agentMachineAllowed(agentCredential(cred), machineID)
}
func (hostAgents) CallerSession(cred ext.AgentCaller) string {
	return callerSessionOf(agentCredential(cred))
}

type hostActions struct{ a *App }

func (h hostActions) ReadDoc(ctx context.Context, owner, taskID, path string, version, offset, limit int) (ext.DocSlice, error) {
	return h.a.readActionDoc(ctx, owner, taskID, path, version, offset, limit)
}

func (h hostJobs) WakeAt(name string, at time.Time) { h.a.wakeAtSB(name, at) }
func (h hostSessions) RunningCount(actor string) (int, error) {
	return h.a.runningSessionCountForActorChecked(actor)
}
func (h hostMachines) OwnsStrict(actor, id string) (bool, error) {
	return h.a.ownsMachineStrictChecked(actor, id)
}
func (h hostMachines) VisibleTo(actor, id string) (bool, error) {
	return h.a.machineVisibleToChecked(actor, id)
}
func (h hostMachines) OwnedIDs(actor string) (map[string]struct{}, error) {
	return h.a.machineIDsOwnedStrictChecked(actor)
}
func (h hostMachines) ActiveOwnedIDs(actor string) (map[string]struct{}, error) {
	return h.a.activeOwnedMachineIDsChecked(actor)
}

func (h hostMachines) LockIdentity() func() { h.a.identityMu.Lock(); return h.a.identityMu.Unlock }
