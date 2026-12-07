package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
)

// audit_alert.go ——在既有 AuditSink 之上叠 ① 结构化 zap JSON 输出 ② 高信号 kind 告警钩子。
// 集中存储 / SIEM / ELK / 异地备份属 ops 基建（design-spec scope-out）；本层只产「结构化事件 + 钩子」。
//
// 装饰器**包**既有 sink（mysqlAudit / memAudit），不动其落库逻辑（审计链 / 保留期 / 取证导出仍在 inner）。
// 对调用方零改：a.audit 仍是 AuditSink 接口；Export / VerifyChain 经委托透传给 inner（取证 / 链校验端点不回归）。

// AuditAlerter 是告警出口：默认 zapAlerter（zap.Warn）；配 webhook 则 httpAlerter（异步 POST）。
type AuditAlerter interface {
	Alert(e AuditEntry, reason string)
}

// alertingAudit 包既有 AuditSink，叠结构化输出 + 告警钩子。
type alertingAudit struct {
	inner    AuditSink
	log      *zap.Logger
	alerter  AuditAlerter
	hotKinds map[AuditKind]struct{} // 触发告警的高信号 kind 集（env 可调）
}

// newAlertingAudit 构建装饰器。hotKinds 为 nil/空 → 用内置默认高信号集。
func newAlertingAudit(inner AuditSink, log *zap.Logger, alerter AuditAlerter, kinds []string, denied AuditKind) *alertingAudit {
	hot := map[AuditKind]struct{}{}
	if len(kinds) == 0 {
		for _, k := range defaultHotAuditKinds(denied) {
			hot[k] = struct{}{}
		}
	} else {
		for _, k := range kinds {
			hot[AuditKind(k)] = struct{}{}
		}
	}
	return &alertingAudit{inner: inner, log: log, alerter: alerter, hotKinds: hot}
}

// defaultHotAuditKinds 内置高信号 kind（env KITE_RELAY_AUDIT_ALERT_KINDS 覆盖）：删机器 / 吊销 token /
// 自更新 / 跨租拒（denyCrossTenant 落的各 op kind 里最严的 shell.open）/ 准入拒绝 / 失败锁定 / 越权角色拒。
// consent.agree 非告警项（高频正常动作）。
func defaultHotAuditKinds(denied AuditKind) []AuditKind {
	return []AuditKind{
		AuditMachineRemove,
		AuditTokenRevoke,
		AuditDaemonUpgrade,
		AuditShellOpen,
		AuditAuthLockout,
		AuditRoleDenied,
		denied,
		AuditMachineDualInstance, // 双实例互顶（tracker 已 10min 去重，不刷屏）
	}
}

// Log 先走既有落库，再产结构化 JSON 输出，命中高信号 kind 触发告警钩子。
func (a *alertingAudit) Log(e AuditEntry) {
	a.inner.Log(e) // 先落库（审计链 / 保留期不变）
	a.observe(e)
}

// LogChecked lets forwardingAudit prove the local append happened before it
// publishes a corresponding central event. Target-less ordinary audit entries use
// this path; shell.close keeps the stronger LogConfirmed/readback contract below.
func (a *alertingAudit) LogChecked(e AuditEntry) error {
	if checked, ok := a.inner.(interface{ LogChecked(AuditEntry) error }); ok {
		if err := checked.LogChecked(e); err != nil {
			return err
		}
	} else {
		a.inner.Log(e)
	}
	a.observe(e)
	return nil
}

// LogConfirmed preserves the inner sink's durable/ambiguous-write result for the
// terminal finalization outbox. Structured logging and alert fan-out happen only after
// the local append is confirmed.
func (a *alertingAudit) LogConfirmed(e AuditEntry) error {
	if confirmed, ok := a.inner.(interface{ LogConfirmed(AuditEntry) error }); ok {
		if err := confirmed.LogConfirmed(e); err != nil {
			return err
		}
	} else {
		a.inner.Log(e)
	}
	a.observe(e)
	return nil
}

func (a *alertingAudit) observe(e AuditEntry) {
	if a.log != nil {
		a.log.Info("audit",
			zap.String("kind", string(e.Kind)),
			zap.String("actor", e.Actor),
			zap.String("machine", e.MachineID),
			zap.String("session", e.SessionID),
			zap.String("sourceIp", e.SourceIP),
			zap.String("result", defaultAuditResult(e.Result)),
			zap.String("target", e.Target),
			zap.String("detail", e.Detail),
			zap.Time("at", auditAtOrNow(e.At)),
		)
	}
	if a.alerter != nil {
		if _, hot := a.hotKinds[e.Kind]; hot {
			a.alerter.Alert(e, "hot-kind")
		}
	}
}

// Query 委托 inner。
func (a *alertingAudit) Query(q AuditQuery) []AuditEntry { return a.inner.Query(q) }

func (a *alertingAudit) QueryChecked(q AuditQuery) ([]AuditEntry, error) {
	return queryAuditChecked(a.inner, q)
}

// VerifyChain 委托 inner（mysqlAudit / memAudit 均实现）；inner 不支持 → 诚实回不支持。
func (a *alertingAudit) VerifyChain() (bool, int64, error) {
	if v, ok := a.inner.(interface {
		VerifyChain() (bool, int64, error)
	}); ok {
		return v.VerifyChain()
	}
	return false, 0, errAuditChainUnsupported
}

// Export 委托 inner（仅 mysqlAudit 实现取证导出）；inner 不支持 → ErrUnsupported（getAuditExport 回 503）。
func (a *alertingAudit) Export(q AuditQuery, w io.Writer) error {
	if e, ok := a.inner.(interface {
		Export(AuditQuery, io.Writer) error
	}); ok {
		return e.Export(q, w)
	}
	return errAuditExportUnsupported
}

// errAuditChainUnsupported / errAuditExportUnsupported 标识 inner 后端不支持链校验 / 取证导出。
var (
	errAuditChainUnsupported  = errAudit("当前审计后端不支持链校验")
	errAuditExportUnsupported = errAudit("当前审计后端不支持导出")
)

type errAudit string

func (e errAudit) Error() string { return string(e) }

func auditAtOrNow(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now()
	}
	return t
}

// ── 告警出口实现 ──

// httpAlerter 是 webhook 告警出口：异步 POST 高信号事件到 env 注入的 webhook（5s 超时、失败仅 warn 不阻断主流程）。
// webhook URL 走 env（KITE_RELAY_AUDIT_ALERT_WEBHOOK，禁硬编码，红线）。
type httpAlerter struct {
	url    string
	client *http.Client
	log    *zap.Logger
}

func newHTTPAlerter(url string, log *zap.Logger) *httpAlerter {
	return &httpAlerter{url: url, client: &http.Client{Timeout: 5 * time.Second}, log: log}
}

func (h *httpAlerter) Alert(e AuditEntry, reason string) {
	// 异步：告警绝不阻断审计主流程（红线 G1：失败仅 warn）。
	go func() {
		body, _ := json.Marshal(map[string]any{
			"kind":    string(e.Kind),
			"actor":   e.Actor,
			"machine": e.MachineID,
			"session": e.SessionID,
			"detail":  e.Detail,
			"result":  defaultAuditResult(e.Result),
			"reason":  reason,
			"at":      auditAtOrNow(e.At).Format(time.RFC3339),
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.url, bytes.NewReader(body))
		if err != nil {
			if h.log != nil {
				h.log.Warn("审计告警 webhook 构建失败（不阻断）", zap.Error(err))
			}
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := h.client.Do(req)
		if err != nil {
			if h.log != nil {
				h.log.Warn("审计告警 webhook 投递失败（不阻断）", zap.Error(err))
			}
			return
		}
		_ = resp.Body.Close()
	}()
}

// pickAlerter 据配置选告警出口：配了 webhook → httpAlerter，否则 zapAlerter 兜底。
func pickAlerter(cfg *Config, log *zap.Logger) AuditAlerter {
	if cfg != nil && cfg.AuditAlertWebhook != "" {
		return newHTTPAlerter(cfg.AuditAlertWebhook, log)
	}
	return ext.NewLogAuditAlerter(log)
}

func (a *alertingAudit) QueryContext(ctx context.Context, q AuditQuery) ([]AuditEntry, error) {
	return queryAuditContext(ctx, a.inner, q)
}
