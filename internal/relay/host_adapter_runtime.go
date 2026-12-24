package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	mcptools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

type hostCA2PurposeBinding struct{ binding *ca2PurposeBinding }

func (hostRuntime) FlushTimestampsCA1(ctx context.Context, db *sql.DB, prefix, idColumn, valueColumn string, values map[ext.Ca1OwnerID]int64) error {
	return flushTimestampsCA1(ctx, db, prefix, idColumn, valueColumn, values)
}

func (h hostRuntime) MailFetchStaleAfter() time.Duration { return h.a.cfg.MailFetchStaleAfter }

func (a *App) SecretBox() *SecretBox { return a.box }

func (a *App) CloudRuntimeSettings() ext.CloudRuntimeSettings {
	cfg := a.cfg
	return ext.CloudRuntimeSettings{
		StorageHistoryImport: cfg.StorageHistoryImportEnabled, TeamPOVOperators: cfg.TeamPOVOperators,
		TeamPOVKey: cfg.SecretHMACKey, KnowledgeBodyHosts: cfg.KnowledgeBodyHosts,
		ContainerModelURL: cfg.ContainerAIBaseURL,
		ContainerSigner:   ext.ObjectSignerConfig{Bucket: cfg.OSSBucket, AccessKeyID: cfg.OSSAccessKeyID, AccessKeySecret: cfg.OSSAccessSecret},
	}
}

func (h hostRuntime) InstallWritebackWorker(run func(context.Context) int) { h.a.writebackWorker = run }

func (h hostRuntime) InstallToolPresentation(skill func(mcptools.ProductSkill) mcptools.ProductSkill, schema func(mcptools.Tool) mcptools.Tool) {
	h.a.extraSkill, h.a.amendToolContract = skill, schema
}

func (h hostRuntime) InstallTextOverlay(o mcptools.TextOverlay) {
	h.a.textOverlay = o
	if h.a.tunnelEdge != nil {
		h.a.tunnelEdge.textOverlay = o
	}
	if s, ok := h.a.dossier.(*mysqlActionDossierStore); ok {
		s.robinSyncLabel = o.Unit("eco.rt.robin_sync.log", nil)
	}
}

func (h hostRuntime) InstallDaemonEnrollment(environment map[string]string, enabled func() bool) {
	if environment != nil {
		h.a.installEnvironment = environment
	}
	h.a.installCodeEnabled = enabled
}

func (h hostRuntime) SetFeatureMetadata(sweep time.Duration, quotes bool, filing *ext.PlatformModelFiling) {
	h.a.machineTokenSweepInterval = sweep
	h.a.mediaQuotesConfigured = quotes
	if filing != nil {
		h.a.modelFiling = filing
	}
}

func (h hostRuntime) RegisterSecretFrames(handle func(string, wire.Frame)) {
	h.a.onSecretFrame = handle
}

func (h hostRuntime) EnableSecretDelivery() { h.a.secretDeliveryAvailable = true }

func (h hostRuntime) RegisterLifecycleStart(phase string, prepare func(context.Context, func(string, ext.LifecycleHandler))) {
	h.a.startLifecycleExtensions = append(h.a.startLifecycleExtensions, func(ctx context.Context, worker *lifecycleWorker) {
		if prepare != nil {
			prepare(ctx, worker.Register)
		}
		h.a.startLoops(ctx, loopPhase(phase))
	})
}
func (h hostRuntime) RegisterAppRunCall(spec ext.AppRunCall) bool {
	if h.a.headlessLeadReqs == nil {
		return false
	}
	run := spec.Run
	_, ok := h.a.headlessLeadReqs.register(run.RunID, HeadlessCall{
		Owner: run.Owner, Kind: "app_run", AppID: "lumi", Purpose: spec.Purpose, Title: spec.Title,
		MachineID: run.MachineID, Agent: run.Agent, StartedAt: run.CreatedAt, Deadline: spec.Deadline,
		NoteCode: spec.Phase, NoteAt: spec.NotedAt,
	})
	return ok
}

func (h hostRuntime) CancelAppRunCall(runID string) {
	if h.a.headlessLeadReqs != nil {
		h.a.headlessLeadReqs.cancel(runID)
	}
}

func (h hostRuntime) NoteAppRunProgress(runID, phase string, at time.Time) {
	if h.a.headlessLeadReqs != nil {
		h.a.headlessLeadReqs.noteProgress(runID, "app_run", phase, at)
	}
}

func (h hostRuntime) DeploymentSettings() ext.DeploymentSettings { return h.a.cfg.DeploymentSettings() }

func (h hostRuntime) PublicWebSettings() ext.PublicWebSettings {
	cfg := h.a.cfg
	return ext.PublicWebSettings{Origins: cfg.WebOrigins, InstallBaseURL: cfg.InstallBaseURL, WebAppBaseURL: cfg.WebAppBaseURL,
		DevAllowAnyOrigin: cfg.DevAllowAnyOrigin, Production: cfg.IsProd()}
}

func (h hostRuntime) StorageListenerSettings() ext.StorageInternalConfig {
	return ext.StorageInternalConfig{Addr: h.a.cfg.StorageInternalAddr, Origin: h.a.cfg.StorageInternalOrigin}
}

func (h hostRuntime) InstallTeamRuntime(readiness func(context.Context, string, string, string) (string, bool), skill func(mcptools.ProductSkill) mcptools.ProductSkill) {
	h.a.readinessKeyGapSource = readiness
	h.a.extraSkill = skill
}

func (h hostRuntime) OwnsHeadlessCall(id, owner, kind string) bool {
	call, ok := h.a.headlessLeadReqs.lookup(id)
	return ok && call.Owner == owner && call.Kind == kind
}

func (h hostRuntime) RunIdempotentCommand(ctx context.Context, owner, name, key, text string, run func() (any, error)) (any, error) {
	return h.a.sessionCommands.run(ctx, owner, name, sessionToolArgs{Key: key, Text: text}, run)
}

func (h hostRuntime) TunnelEnabled() bool { return h.a.tunnelEdge.enabled() }

func (h hostRuntime) BindAppRunStore(read ext.AppRunDetailsReader, stop func(context.Context, string, string) bool) ext.AppRunStore {
	h.a.appRuns.ConfigureDetails(read)
	h.a.stopRunningCall = stop
	return h.a.appRuns
}

func (h hostRuntime) PurposeBindingCA2() ext.Ca2PurposeBinding {
	if binding := h.a.purposeBindingCA2(); binding != nil {
		return hostCA2PurposeBinding{binding: binding}
	}
	return nil
}

func (h hostCA2PurposeBinding) WritePurposeCA2(ctx context.Context, owner string, fn func(context.Context) error) error {
	return h.binding.writePurposeCA2(ctx, owner, fn)
}

func (hostRuntime) AttentionSessionLabel(s ext.Session) string {
	return attentionSessionLabel(Session{Title: s.Title, Agent: s.Agent, Vendor: s.Vendor})
}

func (h hostRuntime) ConfigKeys(plugin string) []string {
	return slices.Clone(h.a.cfg.pluginConfigKeys[plugin])
}

func (hostRuntime) LoadConfig(edition ext.Edition) (*ext.CoreEnv, error) {
	cfg, err := LoadConfig(edition)
	if err != nil {
		return nil, err
	}
	env := coreEnv(cfg)
	return &env, nil
}

func (h hostRuntime) InstallReporters(reporters ext.Reporters) {
	tasks := make(map[string]reportTask, len(reporters.Tasks))
	for name, task := range reporters.Tasks {
		tasks[name] = reportTask{every: task.Every, probe: task.Probe, flush: task.Flush, start: task.Start}
	}
	h.a.reportTasks = tasks
	if reporters.DispatchOps != nil {
		h.a.dispatchOps = reporters.DispatchOps
	}
	if reporters.FlushAudit != nil {
		h.a.flushAudit = reporters.FlushAudit
	}
}

func (h hostRuntime) WithTrafficStageLock(fn func()) {
	if book := h.a.trafficBook; book != nil {
		book.source.WithStageLock(fn)
		return
	}
	fn()
}

func (hostRuntime) ObserveCacheRequest(entity, result string) {
	relayCacheObserver{}.Request(entity, result)
}

func (hostRuntime) ObserveActiveAccount(owner string) { activeAccounts.Observe(owner) }

func (h hostRuntime) PushNew(accountID string, notice *wire.NotificationRecord) {
	h.a.PushNew(accountID, notify.FromRecord(notice))
}

func (h hostRuntime) NoticeRules() []ext.NoticeRule {
	return []ext.NoticeRule{{
		PublicTarget: func(typ, id string, payload json.RawMessage) (wire.NotificationTarget, json.RawMessage) {
			target, public := h.a.noticeRules.PublicTarget(typ, id, payload)
			return wire.NotificationTarget(target), public
		},
		ResolveCategory: func(category, typ string) string {
			return string(h.a.noticeRules.ResolveCategory(notify.Category(category), typ))
		},
	}}
}

func (h hostRuntime) AmendToolContract() func(mcptools.Tool) mcptools.Tool {
	return h.a.amendToolContract
}

func (h hostRuntime) ExtraSkill() func(mcptools.ProductSkill) mcptools.ProductSkill {
	return h.a.extraSkill
}

func (h hostRuntime) FirstActivityAt() func(context.Context, string) time.Time {
	return h.a.firstActivityAt
}

func (h hostRuntime) FirstEnrollHook() func(context.Context, string) {
	return h.a.firstEnrollHook
}

func (h hostRuntime) FirstParty() ext.FirstPartyTickets {
	return h.a.firstParty
}

func (h hostRuntime) FlushAudit() func(context.Context) bool {
	return h.a.flushAudit
}

func (h hostRuntime) MediaQuotesConfigured() bool {
	return h.a.mediaQuotesConfigured
}

func (h hostRuntime) Plugins() []ext.RelayPlugin {
	return h.a.plugins
}

func (h hostRuntime) ReadinessKeyGapSource() func(ctx context.Context, owner, machine, agent string) (code string, handled bool) {
	return h.a.readinessKeyGapSource
}

func (h hostRuntime) AllowHTTP(c *gin.Context, op, actor, machine string) bool {
	return h.a.allowHTTP(c, op, actor, machine)
}

func (h hostRuntime) BroadcastFleet() {
	h.a.broadcastFleet()
}

func (h hostRuntime) DenyCrossTenant(actor, machineID, sessionID, op string) {
	h.a.denyCrossTenant(actor, machineID, sessionID, op)
}

func (h hostRuntime) DenyDemo(op string) gin.HandlerFunc {
	return h.a.denyDemo(op)
}

func (h hostRuntime) ForgetSessionTurnGenerations(sessionID string) {
	h.a.forgetSessionTurnGenerations(sessionID)
}

func (h hostRuntime) HasTeamPolicy() bool {
	return h.a.hasTeamPolicy()
}

func (h hostRuntime) IsDemoActor(actor string) bool {
	return h.a.isDemoActor(actor)
}

func (h hostRuntime) KickSA(name string) {
	h.a.kickSA(name)
}

func (h hostRuntime) LockMachineLifecycle(machineID string) func() {
	return h.a.lockMachineLifecycle(machineID)
}

func (h hostRuntime) LockSessionLifecycle(sessionID string) func() {
	return h.a.lockSessionLifecycle(sessionID)
}

func (h hostRuntime) OnAccessPendingCreated(owner, id string) {
	h.a.onAccessPendingCreated(owner, id)
}

func (h hostRuntime) PublishAgentKeyState(owner string) {
	h.a.publishAgentKeyState(owner)
}

func (h hostRuntime) SelectTermMenuAs(actor string, cmd wire.TermMenuSelect) string {
	return h.a.selectTermMenuAs(actor, nil, cmd)
}

func (h hostRuntime) StartSAJobs(ctx context.Context, names ...string) {
	h.a.startSAJobs(ctx, names...)
}

func (h hostRuntime) WriteAuthorizationCA1(ctx context.Context, owner string, fn func(context.Context) error) error {
	return h.a.writeAuthorizationCA1(ctx, owner, fn)
}

func (h hostRuntime) Has(set map[string]struct{}, agent string) bool {
	return has(set, agent)
}

func (h hostRuntime) KeyAccount(a ext.AgentKeyAnswer) wire.AgentKeyAccount {
	return keyAccount(a)
}

func (h hostRuntime) RelayEdition() ext.Edition {
	return relayEdition()
}

func (h hostRuntime) SanitizeReasonCode(code string) string {
	return sanitizeReasonCode(code)
}

func (h hostRuntime) TeamPolicy() ext.TeamPolicy {
	return h.a.teamPolicy()
}

func (h hostRuntime) ValidMachineID(s string) bool {
	return validMachineID(s)
}

func (h hostRuntime) OnTrafficSample() func([]ext.TrafficUsageRow) {
	return h.a.onTrafficSample
}

func (h hostRuntime) ParseCursorPageQuery(c *gin.Context, defLimit, maxLimit int, cursorParam ...string) (limit int, after *ext.CursorPos, ok bool) {
	return parseCursorPageQuery(c, defLimit, maxLimit, cursorParam...)
}

func (h hostRuntime) SsotSync() ext.WritebackRepository {
	return h.a.ssotSync
}

func (h hostRuntime) WritebackWorker() func(context.Context) int {
	return h.a.writebackWorker
}

func (h hostRuntime) EnsureShellCloseAudit(intent ext.ShellCloseAuditIntent) error {
	value := terminalFinalizationIntent{Key: intent.Key, SessionID: intent.SessionID, MachineID: intent.MachineID}
	if intent.Audit != nil {
		value.ShellAudit = &terminalShellAudit{At: intent.Audit.At, Actor: intent.Audit.Actor, Detail: intent.Audit.Detail}
	}
	return h.a.ensureShellCloseAudit(value)
}
