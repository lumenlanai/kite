package relay

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

// notify_outbound.go —— 通知外发派发器。
//
// 把已有站内事件（本期首发：跨机待授权）除站内角标外，再出站扇出到 owner 配的群机器人 webhook。
// 全部**出站 POST**——daemon 零入站红线不破；异步 fire-and-forget（失败仅 warn，不阻断主授权流程，红线 G1）。
// 安全：消息只带上下文 + 深链回控制台过操作密码门批，**绝不含群内一键批**。

// outboundDispatcher 持渠道配置存储 + HTTP client + 控制台深链基址。
type outboundDispatcher struct {
	store   outboundStore
	webBase string // WebAppBaseURL（拼深链回控制台）
	client  *http.Client
	log     *zap.Logger
	now     func() time.Time
	// afterDeliver 是测试注入的投递完成钩子（prod 为 nil）：让异步扇出可被单测确定性同步 / 捕获。
	afterDeliver func(cfg OutboundChannelConfig, err error)
}

// newOutboundDispatcher 构建派发器。store 非空即可用（内存 / MySQL 均可）；webBase 空 → 深链回落相对路径。
func newOutboundDispatcher(store outboundStore, webBase string, log *zap.Logger) *outboundDispatcher {
	if log == nil {
		log = zap.NewNop()
	}
	return &outboundDispatcher{
		store:   store,
		webBase: strings.TrimRight(webBase, "/"),
		client:  &http.Client{Timeout: 5 * time.Second},
		log:     log,
		now:     time.Now,
	}
}

// authzDeepLink 拼回控制台的深链（落到「等你决定」处理）。webBase 空 → 相对路径。
func (d *outboundDispatcher) authzDeepLink() string {
	return (notify.Target{Kind: "security", Section: "pending"}).Route(d.webBase)
}

// authzPendingMessage 把待授权事件渲成渠道无关消息（红线：只上下文 + 深链，无群内一键批）。
func (d *outboundDispatcher) authzPendingMessage(ev *PendingEvent) notify.OutboundMessage {
	action := "跨机操作"
	switch ev.Action {
	case wire.RemoteActionExec:
		action = "shell 命令"
	case wire.RemoteActionAgent:
		action = "agent 任务委派"
	case wire.RemoteActionFilePut:
		action = "跨机文件写入"
	case wire.RemoteActionFileRead:
		action = "跨机文件读取"
	}
	summary := strings.TrimSpace(ev.Command)
	if r := []rune(summary); len(r) > 100 {
		summary = string(r[:100]) + "…"
	}
	body := fmt.Sprintf("机器 %s 请求对 %s 发起%s。", ev.OriginMachine, ev.TargetMachine, action)
	if summary != "" {
		body += "\n摘要：" + summary
	}
	body += "\n请到控制台的「等你决定」里处理（不在群内直接批准）。"
	return notify.OutboundMessage{
		Title:    "云鸢 · 跨机待授权",
		Body:     body,
		DeepLink: d.authzDeepLink(),
	}
}

// DispatchAuthzPending 把待授权事件异步扇出到 owner 的外发渠道。nil-safe（无派发器 / 无 store / owner 空 → no-op）。
func (d *outboundDispatcher) DispatchAuthzPending(owner string, ev *PendingEvent) {
	if d == nil || d.store == nil || ev == nil || owner == "" || isDevEscapeActor(owner) {
		return
	}
	chans, err := d.store.EnabledForEvent(context.Background(), owner, notify.EventAuthzPending)
	if err != nil {
		d.log.Warn("kite-relay: 外发渠道查询失败", zap.String("owner", owner), zap.Error(err))
		return
	}
	if len(chans) == 0 {
		return
	}
	msg := d.authzPendingMessage(ev)
	for _, cfg := range chans {
		cfg := cfg
		go func() {
			err := d.deliver(context.Background(), cfg, msg)
			if err != nil {
				d.log.Warn("kite-relay: 外发通知投递失败（不阻断主流程）",
					zap.String("provider", string(cfg.Provider)), zap.String("channel", cfg.ID), zap.Error(err))
			}
			if d.afterDeliver != nil {
				d.afterDeliver(cfg, err)
			}
		}()
	}
}

// delegationDeepLink 拼「回控制台委派列表」深链。
func (d *outboundDispatcher) delegationDeepLink(projectID string) string {
	return (notify.Target{Kind: "delegation", ActionProjectID: projectID}).Route(d.webBase)
}

// Resolve only an actual, owner-scoped action. Generic remote commands need
// the audit fallback and must not manufacture an action from a task ID.
func (a *App) dispatchDelegationOutcome(owner string, t DelegatedTask) {
	a.outbound.dispatchDelegationOutcome(owner, t, func(ctx context.Context) string {
		if a.actionRuntime != nil {
			if p, ok, err := a.actionRuntime.GetProject(ctx, owner, "ap_"+t.ID); err == nil && ok {
				return p.ID
			}
		}
		return ""
	})
}

// delegationOutcomeMessage 把委派终态渲成渠道无关消息（done/failed）。
func delegationOutcomeMessage(t DelegatedTask, deepLink string) (notify.OutboundMessage, notify.OutboundEvent) {
	var ev notify.OutboundEvent
	var title, line string
	switch t.Status {
	case DelegationDone:
		ev, title, line = notify.EventDelegationDone, "云鸢 · 委派完成", "委派任务已在 "+t.TargetMachine+" 完成。"
	case DelegationFailed:
		ev, title, line = notify.EventDelegationFailed, "云鸢 · 委派失败", "委派任务在 "+t.TargetMachine+" 失败。"
	default:
		return notify.OutboundMessage{}, ""
	}
	body := line
	if t.Summary != "" {
		body += "\n任务：" + t.Summary
	}
	if t.Status == DelegationDone && t.Result != "" {
		body += "\n结果：" + t.Result
	}
	if t.Status == DelegationFailed && t.Error != "" {
		body += "\n原因：" + t.Error
	}
	return notify.OutboundMessage{Title: title, Body: body, DeepLink: deepLink}, ev
}

// DispatchDelegationOutcome 把委派任务终态（完成/失败）异步扇出到 owner 的外发渠道。nil-safe。
func (d *outboundDispatcher) DispatchDelegationOutcome(owner string, t DelegatedTask, projectID string) {
	d.dispatchDelegationOutcome(owner, t, func(context.Context) string { return projectID })
}

func (d *outboundDispatcher) dispatchDelegationOutcome(owner string, t DelegatedTask, resolveProject func(context.Context) string) {
	if d == nil || d.store == nil || owner == "" || isDevEscapeActor(owner) {
		return
	}
	msg, ev := delegationOutcomeMessage(t, "")
	if ev == "" {
		return // 非终态（running/pending）不外发
	}
	chans, err := d.store.EnabledForEvent(context.Background(), owner, ev)
	if err != nil || len(chans) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	projectID := resolveProject(ctx)
	cancel()
	msg.DeepLink = d.delegationDeepLink(projectID)
	for _, cfg := range chans {
		cfg := cfg
		go func() {
			err := d.deliver(context.Background(), cfg, msg)
			if err != nil {
				d.log.Warn("kite-relay: 委派终态外发投递失败（不阻断）",
					zap.String("provider", string(cfg.Provider)), zap.String("channel", cfg.ID), zap.Error(err))
			}
			if d.afterDeliver != nil {
				d.afterDeliver(cfg, err)
			}
		}()
	}
}

// machineOfflineMessage 把「机器离线」渲成渠道无关消息（红线：只上下文 + 深链回控制台，无群内动作）。
func (d *outboundDispatcher) machineOfflineMessage(machineID, machineLabel string) notify.OutboundMessage {
	return notify.OutboundMessage{
		Title:    "云鸢 · 机器离线",
		Body:     "机器 " + machineLabel + " 已离线（接入程序掉线 / 心跳超时）。若非预期，请检查该机接入程序与网络连通。",
		DeepLink: (notify.Target{Kind: "machine", MachineID: machineID}).Route(d.webBase),
	}
}

// DispatchMachineOffline 把「机器离线」异步扇出到 owner 的外发渠道。nil-safe（无派发器 / owner 空 → no-op）。
func (d *outboundDispatcher) DispatchMachineOffline(owner, machineID, machineLabel string) {
	if d == nil || d.store == nil || owner == "" || isDevEscapeActor(owner) {
		return
	}
	chans, err := d.store.EnabledForEvent(context.Background(), owner, notify.EventMachineOffline)
	if err != nil || len(chans) == 0 {
		return
	}
	msg := d.machineOfflineMessage(machineID, machineLabel)
	for _, cfg := range chans {
		cfg := cfg
		go func() {
			err := d.deliver(context.Background(), cfg, msg)
			if err != nil {
				d.log.Warn("kite-relay: 机器离线外发投递失败（不阻断）",
					zap.String("provider", string(cfg.Provider)), zap.String("channel", cfg.ID), zap.Error(err))
			}
			if d.afterDeliver != nil {
				d.afterDeliver(cfg, err)
			}
		}()
	}
}

// deliver 构建并 POST 一条外发消息（同步返回 error，供异步扇出与测试发送共用）。
func (d *outboundDispatcher) deliver(ctx context.Context, cfg OutboundChannelConfig, msg notify.OutboundMessage) error {
	req, err := notify.BuildWebhookRequest(cfg.Provider, cfg.WebhookURL, cfg.Secret, msg, d.now())
	if err != nil {
		return err
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(pctx, http.MethodPost, req.URL, bytes.NewReader(req.Body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook 返回 HTTP %d", resp.StatusCode)
	}
	return nil
}

// TestSend 同步发一条测试消息到指定渠道（REST /test 用，把失败如实返给用户）。
func (d *outboundDispatcher) TestSend(ctx context.Context, owner, id string) error {
	if d == nil || d.store == nil {
		return fmt.Errorf("外发通知未装配")
	}
	cfg, ok, err := d.store.Get(ctx, owner, id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("渠道不存在")
	}
	msg := notify.OutboundMessage{
		Title:    "云鸢 · 测试通知",
		Body:     "这是一条来自云鸢控制台的测试消息。收到即表示该群机器人 webhook 配置可用。",
		DeepLink: d.authzDeepLink(),
	}
	return d.deliver(ctx, cfg, msg)
}
