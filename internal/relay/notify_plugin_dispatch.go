package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

const (
	notifyDispatchQueueCap    = 256
	notifyDispatchConcurrency = 32
	notifyDispatchTimeout     = 10 * time.Second
	notifyTestTimeout         = 10 * time.Second
	notifyTestRateWindow      = 5 * time.Second
	notifyBackfillRetryMax    = 10
	notifyBackoffInitial      = 30 * time.Second
	notifyBackoffMax          = 5 * time.Minute
	notifyChannelNotConnected = "channel_not_connected"
	notifyDeliveryFailed      = "delivery_failed"
)

// notifyDispatchJob is one trusted internal event waiting to be checked and
// delivered. Deep links are generated inside the worker from the trusted base.
type notifyDispatchJob struct {
	owner        string
	event        notify.OutboundEvent
	title        string
	body         string
	target       notify.Target
	hasLink      bool
	delegationID string
}

type notifyBackoffKey struct {
	owner     string
	installID string
	version   int64
}

type notifyBackoffEntry struct {
	failures  int
	next      time.Time
	permanent bool
}

// notifyPluginDispatcher fans trusted core events out to installed notification
// plugins. The queue boundary sits before subscription lookup.
type notifyPluginDispatcher struct {
	app     *App
	subs    notifySubscriptionStore
	log     *zap.Logger
	webBase string

	queue chan notifyDispatchJob
	sem   chan struct{}
	once  sync.Once

	mu       sync.Mutex
	backoff  map[notifyBackoffKey]notifyBackoffEntry
	testLast map[string]time.Time

	// test hooks (nil in production)
	afterDeliver func(owner, installID string, err error)
	deliverFn    func(ctx context.Context, owner string, install addonInstall, manifest *addon.Manifest, tool string, args json.RawMessage) (json.RawMessage, error)
	testFn       func(ctx context.Context, owner, installID string) error
	now          func() time.Time
}

func newNotifyPluginDispatcher(a *App, subs notifySubscriptionStore, webBase string, log *zap.Logger) *notifyPluginDispatcher {
	if log == nil {
		log = zap.NewNop()
	}
	return &notifyPluginDispatcher{
		app: a, subs: subs, log: log, webBase: strings.TrimRight(webBase, "/"),
		queue:   make(chan notifyDispatchJob, notifyDispatchQueueCap),
		sem:     make(chan struct{}, notifyDispatchConcurrency),
		backoff: map[notifyBackoffKey]notifyBackoffEntry{}, testLast: map[string]time.Time{},
		now: time.Now,
	}
}

func (d *notifyPluginDispatcher) start() {
	if d == nil {
		return
	}
	d.once.Do(func() {
		go d.worker()
	})
}

func (d *notifyPluginDispatcher) worker() {
	for job := range d.queue {
		d.dispatchJob(job)
	}
}

func (d *notifyPluginDispatcher) retryDelay(failures int) time.Duration {
	delay := notifyBackoffInitial
	for i := 1; i < failures && delay < notifyBackoffMax; i++ {
		delay *= 2
	}
	if delay > notifyBackoffMax {
		delay = notifyBackoffMax
	}
	return delay
}

func (d *notifyPluginDispatcher) trustedDeepLink(target notify.Target) string {
	if d.webBase == "" {
		return ""
	}
	base, err := url.Parse(d.webBase)
	if err != nil || base.Scheme != "https" || base.Host == "" {
		return ""
	}
	return target.Route(d.webBase)
}

// enqueue drops a job without blocking when the bounded queue is full.
func (d *notifyPluginDispatcher) enqueue(job notifyDispatchJob) bool {
	if d == nil || d.subs == nil || job.owner == "" || isDevEscapeActor(job.owner) || !job.event.Valid() {
		return false
	}
	d.start()
	select {
	case d.queue <- job:
		return true
	default:
		if d.app != nil && d.app.metrics != nil {
			d.app.metrics.notifyDispatchDropped.Inc()
		}
		return false
	}
}

func (d *notifyPluginDispatcher) dispatchJob(job notifyDispatchJob) {
	if job.delegationID != "" && job.target.ActionProjectID == "" && d.app != nil && d.app.actionRuntime != nil {
		lookupCtx, lookupCancel := context.WithTimeout(context.Background(), 3*time.Second)
		if p, ok, err := d.app.actionRuntime.GetProject(lookupCtx, job.owner, "ap_"+job.delegationID); err == nil && ok {
			job.target.ActionProjectID = p.ID
		}
		lookupCancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), notifyDispatchTimeout+time.Second)
	subs, err := d.subs.enabledForEvent(ctx, job.owner, job.event)
	cancel()
	if err != nil {
		d.log.Warn("kite-relay: 通知渠道订阅查询失败", zap.Error(err))
		return
	}
	if len(subs) == 0 {
		return
	}
	for _, sub := range subs {
		sub := sub
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), notifyDispatchTimeout)
			defer cancel()
			select {
			case d.sem <- struct{}{}:
				defer func() { <-d.sem }()
			case <-ctx.Done():
				return
			}
			d.deliverOne(job, sub)
		}()
	}
}

func (d *notifyPluginDispatcher) deliverOne(job notifyDispatchJob, sub notify.ChannelSubscription) {
	ctx, cancel := context.WithTimeout(context.Background(), notifyDispatchTimeout)
	defer cancel()
	currentSub, ok, err := d.subs.get(ctx, job.owner, sub.InstallID)
	if err != nil || !ok || !currentSub.Enabled || !currentSub.SubscribedTo(job.event) {
		return
	}
	sub = currentSub
	install, manifest, err := d.channelInstall(ctx, job.owner, sub.InstallID)
	if err != nil {
		return
	}
	notice := manifest.Notify
	if notice == nil || !slicesContains(notice.Events, string(job.event)) {
		return
	}
	tool := strings.TrimSpace(notice.SendTool)
	if tool == "" || !notifyToolFixed(manifest, tool) {
		return
	}
	service, err := d.app.addonService(ctx, install.ID)
	if err != nil {
		return
	}
	binding, err := d.app.mcpReadBinding(ctx, service.ID, job.owner)
	if err != nil {
		return
	}
	key := notifyBackoffKey{owner: job.owner, installID: install.ID, version: binding.version()}
	if entry, blocked := d.backoffBlocked(key); blocked {
		_ = entry
		return
	}
	deepLink := d.trustedDeepLink(job.target)
	if job.hasLink && deepLink == "" {
		deepLink = ""
	}
	args, err := notifySendArgs(job.title, job.body, deepLink)
	if err != nil {
		return
	}
	var content json.RawMessage
	if d.deliverFn != nil {
		content, err = d.deliverFn(ctx, job.owner, install, manifest, tool, args)
	} else {
		content, err = d.app.notifyPluginInvoke(ctx, job.owner, install, manifest, service, binding, tool, args, int(notifyDispatchTimeout/time.Second))
	}
	_ = content
	d.auditNotifyInvocation(job.owner, install.ID, service.ID, tool, string(job.event), err)
	now := d.now()
	if err != nil {
		code := mcpFailureCode(err)
		if code == "" || code == "mcp_upstream_error" {
			code = "delivery_failed"
		}
		_ = d.subs.recordDelivery(context.Background(), job.owner, install.ID, now.UnixMilli(), code)
		d.noteFailure(key, notifyDeliveryPermanent(err))
		if d.app != nil {
			d.log.Warn("kite-relay: 通知投递失败", zap.String("installId", install.ID), zap.String("code", code))
		}
		if d.afterDeliver != nil {
			d.afterDeliver(job.owner, install.ID, err)
		}
		return
	}
	_ = d.subs.recordDelivery(context.Background(), job.owner, install.ID, now.UnixMilli(), "")
	d.clearBackoffKey(key)
	if d.afterDeliver != nil {
		d.afterDeliver(job.owner, install.ID, nil)
	}
}

// notifySendArgs renders the fixed send_message input. It has no system event
// key, so a plugin manifest with additionalProperties:false accepts it and an
// agent cannot forge the trusted event context.
func notifySendArgs(title, body, deepLink string) (json.RawMessage, error) {
	return json.Marshal(struct {
		Title    string `json:"title,omitempty"`
		Body     string `json:"body"`
		DeepLink string `json:"deepLink,omitempty"`
	}{Title: title, Body: body, DeepLink: deepLink})
}

func slicesContains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func notifyToolFixed(manifest *addon.Manifest, tool string) bool {
	definition, ok := manifest.Tools[tool]
	return ok && !definition.Internal && definition.Risk == "write" && definition.ConfirmWrite
}

func notifyDeliveryPermanent(err error) bool {
	if err == nil {
		return false
	}
	switch mcpFailureCode(err) {
	case "credential_rejected", "plugin_revoked", "mcp_access_revoked", "mcp_binding_expired", "webhook_invalid_host":
		return true
	}
	switch err.Error() {
	case "credential_rejected", "plugin_revoked", "mcp_access_revoked", "mcp_binding_expired", "webhook_invalid_host":
		return true
	default:
		return false
	}
}

func (d *notifyPluginDispatcher) channelInstall(ctx context.Context, owner, installID string) (addonInstall, *addon.Manifest, error) {
	install, err := d.app.addons.getInstall(ctx, installID)
	if err != nil {
		return install, nil, err
	}
	if install.State != "active" || install.Scope != "user" || install.ScopeID != owner {
		return install, nil, errors.New("channel_not_ready")
	}
	manifest, err := install.manifest()
	if err != nil || manifest.Notify == nil {
		return install, nil, errors.New("channel_not_ready")
	}
	return install, manifest, nil
}

func (d *notifyPluginDispatcher) backoffBlocked(key notifyBackoffKey) (notifyBackoffEntry, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	entry, ok := d.backoff[key]
	if !ok {
		return notifyBackoffEntry{}, false
	}
	if entry.permanent || d.now().Before(entry.next) {
		return entry, true
	}
	delete(d.backoff, key)
	return notifyBackoffEntry{}, false
}

func (d *notifyPluginDispatcher) noteFailure(key notifyBackoffKey, permanent bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	entry := d.backoff[key]
	entry.failures++
	entry.permanent = entry.permanent || permanent
	entry.next = d.now().Add(d.retryDelay(entry.failures))
	d.backoff[key] = entry
}

func (d *notifyPluginDispatcher) clearBackoffKey(key notifyBackoffKey) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.backoff, key)
}

// ClearBackoff resets delivery backoff for one channel, used on reconnect.
func (d *notifyPluginDispatcher) ClearBackoff(owner, installID string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for key := range d.backoff {
		if key.owner == owner && key.installID == installID {
			delete(d.backoff, key)
		}
	}
}

// invokeNotifyPlugin calls one fixed tool of a notification plugin with the
// owner's stored connection. It never applies OpsPolicy write confirmation:
// callers are either the core's trusted events or the owner's test action.
func (a *App) notifyPluginInvoke(ctx context.Context, owner string, install addonInstall, manifest *addon.Manifest,
	service mcpService, binding mcpBinding, tool string, args json.RawMessage, timeoutSec int) (json.RawMessage, error) {
	if !a.opsEnabled() || manifest.Notify == nil {
		return nil, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	definition, ok := manifest.Tools[tool]
	if !ok || definition.Internal {
		return nil, addonProblem{Code: "mcp_input_invalid"}
	}
	if timeoutSec <= 0 {
		timeoutSec = int(notifyDispatchTimeout / time.Second)
	}
	credential, current, err := a.credentialFor(ctx, service, owner, 0)
	if err != nil {
		return nil, err
	}
	defer credential.Ops.Close()
	if current.ServiceID == "" || current.State != "authorized" {
		return nil, mcpFailure("mcp_binding_required", "")
	}
	if binding.Stored == "revoked" || binding.State == "revoked" {
		return nil, mcpFailure("mcp_access_revoked", "")
	}
	d := addonDispatch{
		install: install, manifest: manifest, definition: definition, service: service,
		call: opsCall{Member: owner}, tool: tool, args: args,
		meta: map[string]any{"com.lumenlan.kite/locale": "zh"}, timeout: timeoutSec,
	}
	attempt := a.dispatchAddonTool(ctx, d, credential, current)
	if attempt.err != nil {
		return attempt.safe, attempt.err
	}
	return attempt.safe, nil
}

// TestInstall sends the plugin's test tool with an empty object argument.
func (d *notifyPluginDispatcher) TestInstall(ctx context.Context, owner, installID string) (err error) {
	auditTool := "test_webhook"
	if d != nil && d.app != nil {
		defer func() {
			target := installID
			if d.app.mcp != nil && d.app.mcp.store.db != nil {
				if service, serviceErr := d.app.addonService(context.WithoutCancel(ctx), installID); serviceErr == nil {
					target = service.ID
				}
			}
			d.auditNotifyInvocation(owner, installID, target, auditTool, "", err)
		}()
	}
	if d == nil || d.app == nil {
		return addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	if !d.allowTest(owner, installID) {
		return mcpError{code: "rate_limited"}
	}
	install, manifest, err := d.channelInstall(ctx, owner, installID)
	if err != nil {
		return addonProblem{Code: "not_found"}
	}
	service, err := d.app.addonService(ctx, install.ID)
	if err != nil {
		return addonProblem{Code: "not_found"}
	}
	binding, err := d.app.mcpReadBinding(ctx, service.ID, owner)
	if err != nil {
		return err
	}
	status := connectionStatus(install, manifest, service, binding, mcpNow())
	if (status != "connected" && status != "expiring") || binding.State != "authorized" {
		return mcpError{code: notifyChannelNotConnected}
	}
	notice := manifest.Notify
	if notice == nil {
		return addonProblem{Code: "not_found"}
	}
	tool := strings.TrimSpace(notice.TestTool)
	if tool == "" {
		tool = strings.TrimSpace(notice.SendTool)
	}
	if tool == "" || !notifyToolFixed(manifest, tool) {
		return addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	auditTool = tool
	if d.testFn != nil {
		err := d.testFn(ctx, owner, installID)
		if err == nil {
			d.ClearBackoff(owner, installID)
			d.app.notifyMarkDelivered(ctx, owner, installID)
		}
		return err
	}
	_, err = d.app.notifyPluginInvoke(ctx, owner, install, manifest, service, binding, tool, json.RawMessage(`{}`), int(notifyTestTimeout/time.Second))
	if err == nil {
		d.ClearBackoff(owner, installID)
		d.app.notifyMarkDelivered(ctx, owner, installID)
	}
	return err
}

func (d *notifyPluginDispatcher) auditNotifyInvocation(owner, installID, target, tool, event string, err error) {
	if d == nil || d.app == nil || d.app.audit == nil {
		return
	}
	result := "ok"
	code := ""
	if err != nil {
		result = "failed"
		code = mcpFailureCode(err)
		if code == "" {
			code = notifyDeliveryFailed
		}
	}
	detail, _ := json.Marshal(map[string]any{"installId": installID, "tool": tool, "event": event})
	entryDetail, _ := json.Marshal(map[string]any{"installId": installID, "tool": tool, "event": event, "errorCode": code})
	d.app.audit.Log(AuditEntry{Kind: "mcp.tool.call", Actor: owner, Target: target, Result: result, Detail: string(detail)})
	d.app.audit.Log(AuditEntry{Kind: "mcp.egress", Actor: owner, Target: target, Result: result, Detail: string(entryDetail)})
}

func (d *notifyPluginDispatcher) allowTest(owner, installID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	key := owner + "\x00" + installID
	now := d.now()
	for id, at := range d.testLast {
		if now.Sub(at) >= notifyTestRateWindow {
			delete(d.testLast, id)
		}
	}
	if last, ok := d.testLast[key]; ok && now.Sub(last) < notifyTestRateWindow {
		return false
	}
	if len(d.testLast) >= 4096 {
		var oldestID string
		var oldest time.Time
		for id, at := range d.testLast {
			if oldestID == "" || at.Before(oldest) {
				oldestID, oldest = id, at
			}
		}
		if oldestID != "" {
			delete(d.testLast, oldestID)
		}
	}
	d.testLast[key] = now
	return true
}

// ForgetInstall clears delivery backoff and test throttling for an uninstalled channel.
func (d *notifyPluginDispatcher) ForgetInstall(owner, installID string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for key := range d.backoff {
		if key.owner == owner && key.installID == installID {
			delete(d.backoff, key)
		}
	}
	delete(d.testLast, owner+"\x00"+installID)
}

// ForgetOwner clears all per-channel state owned by a deleted account.
func (d *notifyPluginDispatcher) ForgetOwner(owner string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for key := range d.backoff {
		if key.owner == owner {
			delete(d.backoff, key)
		}
	}
	prefix := owner + "\x00"
	for key := range d.testLast {
		if strings.HasPrefix(key, prefix) {
			delete(d.testLast, key)
		}
	}
}

func (a *App) notifyMarkDelivered(ctx context.Context, owner, installID string) {
	if a.notifySubs == nil {
		return
	}
	_ = a.notifySubs.recordDelivery(ctx, owner, installID, mcpNow(), "")
}

// Authz pending message (context + console link only; never an in-group approval).
func (d *notifyPluginDispatcher) authzPendingMessage(ev *PendingEvent) (string, string, notify.Target) {
	actionKey := "notify.event.authz.action.other"
	switch ev.Action {
	case wire.RemoteActionExec:
		actionKey = "notify.event.authz.action.exec"
	case wire.RemoteActionAgent:
		actionKey = "notify.event.authz.action.agent"
	case wire.RemoteActionFilePut:
		actionKey = "notify.event.authz.action.file_put"
	case wire.RemoteActionFileRead:
		actionKey = "notify.event.authz.action.file_read"
	}
	summary := strings.TrimSpace(ev.Command)
	if r := []rune(summary); len(r) > 100 {
		summary = string(r[:100]) + "…"
	}
	body := agenttext.T(agenttext.ZH, "notify.event.authz.body", agenttext.P{
		"origin": ev.OriginMachine, "target": ev.TargetMachine,
		"action": agenttext.T(agenttext.ZH, actionKey, nil),
	})
	if summary != "" {
		body += "\n" + agenttext.T(agenttext.ZH, "notify.event.authz.summary", agenttext.P{"summary": summary})
	}
	body += "\n" + agenttext.T(agenttext.ZH, "notify.event.authz.hint", nil)
	return agenttext.T(agenttext.ZH, "notify.event.authz.title", nil), body, notify.Target{Kind: "security", Section: "pending"}
}

func (d *notifyPluginDispatcher) DispatchAuthzPending(owner string, ev *PendingEvent) {
	if d == nil || ev == nil {
		return
	}
	title, body, target := d.authzPendingMessage(ev)
	d.enqueue(notifyDispatchJob{owner: owner, event: notify.EventAuthzPending, title: title, body: body, target: target, hasLink: true})
}

func delegationOutcomeMessage(t DelegatedTask, deepLink string) (title, body string, ev notify.OutboundEvent) {
	switch t.Status {
	case DelegationDone:
		ev = notify.EventDelegationDone
		title = agenttext.T(agenttext.ZH, "notify.event.delegation.done.title", nil)
		body = agenttext.T(agenttext.ZH, "notify.event.delegation.done.line", agenttext.P{"machine": t.TargetMachine})
	case DelegationFailed:
		ev = notify.EventDelegationFailed
		title = agenttext.T(agenttext.ZH, "notify.event.delegation.failed.title", nil)
		body = agenttext.T(agenttext.ZH, "notify.event.delegation.failed.line", agenttext.P{"machine": t.TargetMachine})
	default:
		return "", "", ""
	}
	if t.Summary != "" {
		body += "\n" + agenttext.T(agenttext.ZH, "notify.event.delegation.task", agenttext.P{"summary": t.Summary})
	}
	if t.Status == DelegationDone && t.Result != "" {
		body += "\n" + agenttext.T(agenttext.ZH, "notify.event.delegation.result", agenttext.P{"result": t.Result})
	}
	if t.Status == DelegationFailed && t.Error != "" {
		body += "\n" + agenttext.T(agenttext.ZH, "notify.event.delegation.reason", agenttext.P{"reason": t.Error})
	}
	if deepLink != "" {
		body += "\n" + deepLink
	}
	return title, body, ev
}

// dispatching delegation outcome (kept for the two business triggers).
func (a *App) dispatchDelegationOutcome(owner string, t DelegatedTask) {
	title, body, ev := delegationOutcomeMessage(t, "")
	if ev == "" {
		return
	}
	if a.notifyChannels != nil {
		a.notifyChannels.enqueue(notifyDispatchJob{owner: owner, event: ev, title: title, body: body,
			target: notify.Target{Kind: "delegation"}, hasLink: true, delegationID: t.ID})
	}
}

func (d *notifyPluginDispatcher) DispatchDelegationOutcome(owner string, t DelegatedTask, projectID string) {
	title, body, ev := delegationOutcomeMessage(t, "")
	if ev == "" {
		return
	}
	d.enqueue(notifyDispatchJob{owner: owner, event: ev, title: title, body: body,
		target: notify.Target{Kind: "delegation", ActionProjectID: projectID}, hasLink: true})
}

func (d *notifyPluginDispatcher) machineOfflineMessage(machineID, machineLabel string) (string, string, notify.Target) {
	return agenttext.T(agenttext.ZH, "notify.event.offline.title", nil),
		agenttext.T(agenttext.ZH, "notify.event.offline.body", agenttext.P{"machine": machineLabel}),
		notify.Target{Kind: "machine", MachineID: machineID}
}

func (d *notifyPluginDispatcher) DispatchMachineOffline(owner, machineID, machineLabel string) {
	if d == nil {
		return
	}
	title, body, target := d.machineOfflineMessage(machineID, machineLabel)
	d.enqueue(notifyDispatchJob{owner: owner, event: notify.EventMachineOffline, title: title, body: body, target: target, hasLink: true})
}
