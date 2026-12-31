package ext

import (
	"context"
	"database/sql"
	"io"
	"strings"
	"time"

	"go.uber.org/zap"
)

// AuditKind 是审计条目的类别。
type AuditKind string

// AuditKindProvider registers standalone audit kinds for the compiled plugin.
type AuditKindProvider interface {
	AuditKinds() []AuditKind
}

// AuditAlerter receives entries selected by relay's alert policy.
type AuditAlerter interface {
	Alert(e AuditEntry, reason string)
}

// AuditEntry 是统一审计记录，可用哈希链核验完整性。
type AuditEntry struct {
	ContentLength         int             `json:"-"`
	PermissionMode, Model string          `json:"-"`
	Ctx                   context.Context `json:"-"` // optional execution context; never serialized or included in the audit hash
	At                    time.Time       `json:"at"`
	Kind                  AuditKind       `json:"kind"` // = action
	MachineID             string          `json:"machineId,omitempty"`
	SessionID             string          `json:"sessionId,omitempty"`
	Actor                 string          `json:"actor,omitempty"`    // 谁触发（JWT sub / daemon / system）
	SourceIP              string          `json:"sourceIp,omitempty"` // 来源 IP（HTTP/WS 透传）
	UA                    string          `json:"ua,omitempty"`       // User-Agent（移动 / 微信 UA 可辨）
	Target                string          `json:"target,omitempty"`   // 受作用对象（path / cmd 原文 / shareId）
	Result                string          `json:"result,omitempty"`   // ok | denied | error | locked
	Detail                string          `json:"detail,omitempty"`   // 人读摘要（兼容旧）

	// 委托来源标注（手机应用 delegated-scope 受理面）：delegated 短票访问的来源与 scope 集。
	// **故意不入 auditFields 哈希链**（auditFields 字段序被现网旧链冻结、禁改；delegated 标注属观察性、非防伪链
	// 事实——入链的安全关键身份是 actor=sub）。**注：mysqlAudit 落库列表未含此二字段**（不做 schema 迁移），故仅
	// 内存 sink 的 Query/查询接口可见；跨库持久 + 防伪的来源锚点落 auth.login 的 Detail="delegated"（见 handleWebConnect）。
	AuthMode string   `json:"authMode,omitempty"` // "delegated"；"login" = 非网页登录票越界被拒（C1）；空=account/daemon/dev 直连，零回归
	Scopes   []string `json:"scopes,omitempty"`   // delegated 短票携带的 scope 集
	Via      string   `json:"via,omitempty"`      // team edition source, outside the frozen audit hash

	// 链字段（sink 内部填，不由调用方传；JSON 导出取证用，查询接口也回出供核验）。
	ChainSeq  int64  `json:"chainSeq,omitempty"`
	PrevHash  string `json:"prevHash,omitempty"`
	EntryHash string `json:"entryHash,omitempty"`
}

// AuditQuery 是检索条件（可按机器 / 会话 / 时间窗 / 类别过滤，KITE-AC-F5-02）。
type AuditQuery struct {
	MaxRows            int
	CallsByActor       bool
	RestrictedMachines []string
	AllowedSessions    []string
	// Actor and MachineIDs form an OR visibility scope, ANDed with other filters.
	Actor          string
	MachineIDs     []string
	Scoped         bool
	AllowedActors  []string
	AllowedTargets []string
	// OwnKinds are visible only to the person who did them: rows of these kinds need
	// Actor == OwnActor and are never exposed through machine ownership.
	OwnKinds             []AuditKind
	OwnActor             string
	ExactActor           string
	Kinds                []AuditKind
	Result               string
	Search               string
	Offset               int
	MachineID            string
	SessionID            string
	MachineKindTimeIndex bool // internal bounded machine/kind/time recovery query
	TargetNotEmpty       bool
	Results              []string
	Target               string
	Since                time.Time
	Until                time.Time
	Kind                 AuditKind
	Limit                int
}

// AuditOutput is the assembled local/forwarding audit sink available at plugin installation.
type AuditSink interface {
	Log(AuditEntry)
	Query(AuditQuery) []AuditEntry
}

type AuditOutput interface {
	AuditSink
	LogChecked(AuditEntry) error
	QueryChecked(AuditQuery) ([]AuditEntry, error)
	QueryContext(context.Context, AuditQuery) ([]AuditEntry, error)
	VerifyChain() (bool, int64, error)
	Export(AuditQuery, io.Writer) error
}

type CheckedAuditLog interface{ LogChecked(AuditEntry) error }

type AuditWrapper interface{ WrapAudit(AuditOutput) AuditOutput }

type OutboundAuditWrapper interface {
	WrapOutboundAudit(AuditOutput, ReporterConfig, *sql.DB, *zap.Logger) AuditOutput
}

type AuditCommitObserver interface {
	AfterAuditCommit(AuditEntry, func(AuditSink) error) error
}

type AuditTransactionPreparer interface {
	PrepareAuditTransaction(AuditEntry) (AuditOutput, AuditEntry)
}

func ScanAuditRow(sc RowScanner, withVia bool) (AuditEntry, error) {
	var e AuditEntry
	var kind string
	fields := []any{&e.At, &kind, &e.MachineID, &e.SessionID, &e.Actor, &e.SourceIP, &e.UA, &e.Target,
		&e.Result, &e.Detail, &e.ChainSeq, &e.PrevHash, &e.EntryHash}
	if withVia {
		fields = append(fields, &e.Via)
	}
	if err := sc.Scan(fields...); err != nil {
		return AuditEntry{}, err
	}
	e.Kind = AuditKind(kind)
	return e, nil
}

// checkedAuditQuery is used by crash-replay compensation.  The legacy Query shape
// intentionally returns only rows, so mysql errors used to be indistinguishable from an
// empty result.  A replay dedupe check must never treat an unavailable database as
// confirmed absence and append a duplicate audit record.
type checkedAuditQuery interface {
	QueryChecked(q AuditQuery) ([]AuditEntry, error)
}

func QueryAuditContext(ctx context.Context, sink AuditSink, q AuditQuery) ([]AuditEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if checked, ok := sink.(interface {
		QueryContext(context.Context, AuditQuery) ([]AuditEntry, error)
	}); ok {
		return checked.QueryContext(ctx, q)
	}
	return QueryAuditChecked(sink, q)
}

func QueryAuditChecked(sink AuditSink, q AuditQuery) ([]AuditEntry, error) {
	if checked, ok := sink.(checkedAuditQuery); ok {
		return checked.QueryChecked(q)
	}
	return sink.Query(q), nil
}

// zapAlerter 是默认告警出口：把高信号审计事件以 zap.Warn 打出（运维据日志关键字告警）。
type zapAlerter struct{ log *zap.Logger }

func (z *zapAlerter) Alert(e AuditEntry, reason string) {
	if z.log == nil {
		return
	}
	z.log.Warn("审计告警",
		zap.String("reason", reason),
		zap.String("kind", string(e.Kind)),
		zap.String("actor", e.Actor),
		zap.String("machine", e.MachineID),
		zap.String("sourceIp", e.SourceIP),
		zap.String("result", auditResultOrOK(e.Result)),
		zap.String("detail", e.Detail),
	)
}

// NewLogAuditAlerter returns the relay's default logging alert sink.
func NewLogAuditAlerter(log *zap.Logger) AuditAlerter { return &zapAlerter{log: log} }

func auditResultOrOK(result string) string {
	if strings.TrimSpace(result) == "" {
		return "ok"
	}
	return result
}
