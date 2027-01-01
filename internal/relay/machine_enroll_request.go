package relay

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/mod/semver"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/kit/textx"
)

// machine_enroll_request.go —— C13「接入新电脑的授权进『等你决定』」的 relay 侧。
//
// 三段：
//  1. 登记处 machineEnrollRegistry：凭证签发（只存 sha256）、一次性置位、10 分钟过期、申请与卡的状态机
//     凭证与申请都只在 relay 内存里（relay 单实例）；重启后全部失效，电脑端收到「凭证无效」
//     就改走机器码。
//  2. 电脑端 → relay：POST /v1/machines/enroll-requests（凭证本身就是鉴权，不带登录票）。
//  3. 网页 → relay：…/:id/approve|reject|outcome（本人登录票）；同意之后由网页拿用户自己的登录票调账号服务
//     现有的 device approve，relay 不代批。
//
// 卡与 REST / WS / MCP 共用 access_decision.go 里的同一个投影：en_<requestId>。

// 接入凭证与申请的生命周期参数。
const (
	enrollTicketTTL           = 10 * time.Minute
	enrollTicketPerOwner      = 5
	enrollIdempotencyWindow   = 10 * time.Minute
	enrollDeviceCodeMaxTTL    = 600 // 秒：relay 取 min(电脑端报的 expiresIn, 它)
	enrollRecordRetention     = time.Hour
	enrollUserCodeMaxLen      = 256
	enrollTicketMaxLen        = 200
	enrollHostnameMaxLen      = 255
	enrollPlatformMaxLen      = 64
	enrollMinDaemonVersion    = "v0.29.3"
	enrollKiteLegalProduct    = "kite"
	enrollRequestIDPrefix     = "er_"
	enrollStatusIssued        = "issued"
	enrollStatusWaitingUser   = "waiting_user"
	enrollStatusApproving     = "approving"
	enrollStatusApproved      = "approved"
	enrollStatusEnrolled      = "enrolled"
	enrollStatusRejected      = "rejected"
	enrollStatusExpired       = "expired"
	enrollStatusFailed        = "failed"
	enrollOutcomeApproved     = "approved"
	enrollOutcomeFailed       = "failed"
	enrollCodeMachineMismatch = "machine_mismatch"
	enrollCodeExpired         = "expired"
	enrollCodeOwnerMismatch   = "owner_mismatch"
)

// enrollFailureCodes 是网页可以回报的失败码（卡上的 code）。服务端原话不上屏，只认这些码。
var enrollFailureCodes = map[string]bool{
	"machine_mismatch":       true,
	"machine_quota_exceeded": true,
	"membership_unavailable": true,
	"legal_consent_required": true,
	"expired":                true,
	"unavailable":            true,
	"owner_mismatch":         true,
}

// enrollTerminalFailureCodes 是回报后立刻把申请置为终态 failed 的码：网页核对不上（I-E4）与账号服务明确说
// 机器码已过期。名额 / 会员 / 条款 / 暂时不可用留在「正在接入」，卡上可以按同一个码重试。
var enrollTerminalFailureCodes = map[string]bool{
	enrollCodeMachineMismatch: true,
	enrollCodeExpired:         true,
	enrollCodeOwnerMismatch:   true,
}

var (
	errEnrollTicketInvalid   = errors.New("enroll_ticket_invalid")
	errEnrollTicketUsed      = errors.New("enroll_ticket_used")
	errEnrollTicketExpired   = errors.New("enroll_ticket_expired")
	errEnrollTooManyPending  = errors.New("too_many_pending")
	errEnrollNotFound        = errors.New("not_found")
	errEnrollOwnerMismatch   = errors.New("enroll_request_owner_mismatch")
	errEnrollDecisionSettled = errors.New("decision_settled")
	errMachineEnrollDisabled = errors.New("machine_enroll_unavailable")
)

// enrollRecord 是一次接入申请的现态（一份投影供卡、REST、MCP 共用）。
type enrollRecord struct {
	ID        string
	Owner     string
	Origin    accessParty
	SessionID string

	ticket            [32]byte
	ticketUsed        bool
	State             string
	Code              string
	UserCode          string
	Hostname          string
	OS                string
	Platform          string
	NetworkAddr       string
	ReportedMachineID string
	MachineID         string

	IssuedAt   time.Time
	CreatedAt  time.Time // 电脑端提交时刻（卡上的 createdAt）
	ExpiresAt  time.Time
	ApprovedAt time.Time
	ResolvedAt time.Time
}

// hasCard 报告这条申请有没有过一张卡：电脑端还没提交时没有卡（I-E1 的反面），不论查询状态是什么。
func (r enrollRecord) hasCard() bool { return !r.CreatedAt.IsZero() }

func (r enrollRecord) terminal() bool {
	switch r.State {
	case enrollStatusEnrolled, enrollStatusRejected, enrollStatusExpired, enrollStatusFailed:
		return true
	}
	return false
}

// expired 报告这条申请按现态是否已过有效窗口：等用户 / 正在接入按提交时刻 + min(电脑端报的有效期, 600s)；
// 已同意（账号服务已批准）不按这个窗口过期（「APPROVED 不会过期」），但同样有 1 小时兜底，
// 否则没人入册的申请会一直留在内存里。
func (r enrollRecord) expired(now time.Time) bool {
	if r.terminal() {
		return false
	}
	switch r.State {
	case enrollStatusIssued:
		return !now.Before(r.ExpiresAt)
	case enrollStatusWaitingUser, enrollStatusApproving:
		return !now.Before(r.ExpiresAt)
	case enrollStatusApproved:
		if r.ApprovedAt.IsZero() {
			return false
		}
		return now.Sub(r.ApprovedAt) >= enrollDeviceCodeMaxTTL*time.Second
	}
	return false
}

// cardStatus 把申请状态投成卡上的 cardStatus。
func (r enrollRecord) cardStatus() string {
	switch r.State {
	case enrollStatusWaitingUser:
		return accessCardPending
	case enrollStatusApproving:
		return accessCardApproving
	case enrollStatusApproved:
		return accessCardApproved
	case enrollStatusEnrolled:
		return accessCardEnrolled
	case enrollStatusRejected:
		return accessCardRejected
	case enrollStatusExpired:
		return accessCardExpired
	case enrollStatusFailed:
		return accessCardFailed
	}
	return ""
}

type enrollIdemEntry struct {
	requestID string
	at        time.Time
}

// machineEnrollRegistry 是凭证与申请的内存登记处（一把锁，时钟可注入）。
type machineEnrollRegistry struct {
	mu       sync.Mutex
	byID     map[string]*enrollRecord
	byTicket map[[32]byte]string
	idem     map[string]enrollIdemEntry
	outbox   []enrollRecord
	sink     func(context.Context, []enrollRecord)
	now      func() time.Time
}

func newMachineEnrollRegistry() *machineEnrollRegistry {
	return &machineEnrollRegistry{
		byID:     map[string]*enrollRecord{},
		byTicket: map[[32]byte]string{},
		idem:     map[string]enrollIdemEntry{},
		now:      time.Now,
	}
}

// issue 签发一张新凭证（ISSUED）。同一个 owner + 同一个幂等键在 10 分钟内回同一个申请：
// 凭证只以 sha256 存放（I-E6），所以重放时不能回同一串凭证原文——申请还没被消费时重新签发一张绑在
// 同一个 requestId 上（旧凭证随之作废），requestId / expiresAt / 安装命令都不变；已经被消费时只回
// requestId 与到期时刻，不再给凭证。replayed=true 表示这次是幂等重放。
func (r *machineEnrollRegistry) issue(owner string, origin accessParty, sessionID, idemKey string) (enrollRecord, string, bool, error) {
	r.mu.Lock()
	defer r.unlockAndDeliver()
	now := r.now()
	r.sweepLocked(now)
	if idemKey != "" {
		key := owner + "\x00" + idemKey
		if entry, ok := r.idem[key]; ok {
			if now.Sub(entry.at) < enrollIdempotencyWindow {
				if rec := r.byID[entry.requestID]; rec != nil {
					if rec.State == enrollStatusIssued && !rec.ticketUsed && now.Before(rec.ExpiresAt) {
						ticket := newEnrollTicket()
						r.bindTicketLocked(rec, ticket)
						return *rec, ticket, true, nil
					}
					return *rec, "", true, nil
				}
			}
			delete(r.idem, key)
		}
	}
	unused := 0
	for _, rec := range r.byID {
		if rec.Owner == owner && !rec.ticketUsed && rec.State == enrollStatusIssued && !rec.expired(now) {
			unused++
		}
	}
	if unused >= enrollTicketPerOwner {
		return enrollRecord{}, "", false, errEnrollTooManyPending
	}
	rec := &enrollRecord{
		ID:        enrollRequestIDPrefix + ids.RandomHex(16),
		Owner:     owner,
		Origin:    origin,
		SessionID: sessionID,
		State:     enrollStatusIssued,
		IssuedAt:  now,
		ExpiresAt: now.Add(enrollTicketTTL),
	}
	ticket := newEnrollTicket()
	r.bindTicketLocked(rec, ticket)
	r.byID[rec.ID] = rec
	if idemKey != "" {
		r.idem[owner+"\x00"+idemKey] = enrollIdemEntry{requestID: rec.ID, at: now}
	}
	return *rec, ticket, false, nil
}

func (r *machineEnrollRegistry) bindTicketLocked(rec *enrollRecord, ticket string) {
	if rec.ticket != ([32]byte{}) {
		delete(r.byTicket, rec.ticket)
	}
	rec.ticket = sha256.Sum256([]byte(strings.TrimSpace(ticket)))
	r.byTicket[rec.ticket] = rec.ID
}

// submit 电脑端带凭证提交申请（ISSUED → WAITING_USER）。created=true 表示这次新建了卡，
// 调用方据此建通知、推 pending 帧。
func (r *machineEnrollRegistry) submit(ticket, userCode string, expiresIn int, hostname, os, platform, networkAddr, reportedMachineID string) (enrollRecord, bool, error) {
	r.mu.Lock()
	defer r.unlockAndDeliver()
	now := r.now()
	r.sweepLocked(now)
	tid, ok := r.byTicket[sha256.Sum256([]byte(strings.TrimSpace(ticket)))]
	if !ok {
		return enrollRecord{}, false, errEnrollTicketInvalid
	}
	rec := r.byID[tid]
	if rec == nil {
		return enrollRecord{}, false, errEnrollTicketInvalid
	}
	if rec.ticketUsed {
		return *rec, false, errEnrollTicketUsed
	}
	// 一张没被消费的凭证只可能停在 ISSUED；其余状态说明它已经过期（sweepLocked 刚刚把它置成终态）。
	if rec.State != enrollStatusIssued || rec.expired(now) {
		if !rec.terminal() {
			r.expireLocked(rec, now, false)
		}
		return *rec, false, errEnrollTicketExpired
	}
	ttl := expiresIn
	if ttl <= 0 || ttl > enrollDeviceCodeMaxTTL {
		ttl = enrollDeviceCodeMaxTTL
	}
	rec.ticketUsed = true
	rec.State = enrollStatusWaitingUser
	rec.UserCode = userCode
	rec.Hostname = hostname
	rec.OS = os
	rec.Platform = platform
	rec.NetworkAddr = networkAddr
	rec.ReportedMachineID = reportedMachineID
	rec.CreatedAt = now
	rec.ExpiresAt = now.Add(time.Duration(ttl) * time.Second)
	return *rec, true, nil
}

// approve 是本人网页点了「同意接入」：WAITING_USER / APPROVING → APPROVING，可重复调用并回同一份机器码。
func (r *machineEnrollRegistry) approve(owner, id string) (enrollRecord, error) {
	r.mu.Lock()
	defer r.unlockAndDeliver()
	now := r.now()
	r.sweepLocked(now)
	rec := r.ownedLocked(owner, id)
	if rec == nil {
		return enrollRecord{}, errEnrollNotFound
	}
	switch rec.State {
	case enrollStatusWaitingUser:
		rec.State = enrollStatusApproving
		rec.ApprovedAt = now
		rec.Code = ""
		return *rec, nil
	case enrollStatusApproving, enrollStatusApproved:
		return *rec, nil
	}
	return *rec, errEnrollDecisionSettled
}

// reject 是本人网页点了「拒绝」：WAITING_USER / APPROVING → REJECTED（终态）。
func (r *machineEnrollRegistry) reject(owner, id string) (enrollRecord, error) {
	r.mu.Lock()
	defer r.unlockAndDeliver()
	now := r.now()
	r.sweepLocked(now)
	rec := r.ownedLocked(owner, id)
	if rec == nil {
		return enrollRecord{}, errEnrollNotFound
	}
	switch rec.State {
	case enrollStatusWaitingUser, enrollStatusApproving:
		r.terminalLocked(rec, enrollStatusRejected, "", now, true)
		return *rec, nil
	}
	return *rec, errEnrollDecisionSettled
}

// outcome 是网页调完账号服务之后的回报（APPROVING 的两条出口）。
func (r *machineEnrollRegistry) outcome(owner, id, result, code string) (enrollRecord, error) {
	r.mu.Lock()
	defer r.unlockAndDeliver()
	now := r.now()
	r.sweepLocked(now)
	rec := r.ownedLocked(owner, id)
	if rec == nil {
		return enrollRecord{}, errEnrollNotFound
	}
	switch result {
	case enrollOutcomeApproved:
		switch rec.State {
		case enrollStatusApproving:
			rec.State = enrollStatusApproved
			rec.Code = ""
			return *rec, nil
		case enrollStatusApproved:
			return *rec, nil
		case enrollStatusEnrolled:
			// 入册已经发生：同一终态的重复回报幂等。
			return *rec, nil
		}
		return *rec, errEnrollDecisionSettled
	case enrollOutcomeFailed:
		switch rec.State {
		case enrollStatusApproving:
			if enrollTerminalFailureCodes[code] {
				r.terminalLocked(rec, enrollStatusFailed, code, now, true)
			} else {
				rec.Code = code
			}
			return *rec, nil
		case enrollStatusFailed:
			if rec.Code == code {
				return *rec, nil
			}
			return *rec, errEnrollDecisionSettled
		}
		return *rec, errEnrollDecisionSettled
	}
	return *rec, errEnrollDecisionSettled
}

// bindEnroll 核「账号票本人 == 申请 owner」（I-E5）：不符时把申请记成 failed(owner_mismatch) 并回错，
// 调用方不签 token。over 为 nil 时表示这个编号不存在或不属于这个账号，同样不签。
func (r *machineEnrollRegistry) bindEnroll(owner, id string) (enrollRecord, error) {
	r.mu.Lock()
	defer r.unlockAndDeliver()
	now := r.now()
	r.sweepLocked(now)
	rec := r.byID[id]
	if rec == nil {
		return enrollRecord{}, errEnrollOwnerMismatch
	}
	if rec.Owner != owner {
		// 不是本人拿别人的编号来入册：这张申请作废，绝不为它签 token。
		r.terminalLocked(rec, enrollStatusFailed, enrollCodeOwnerMismatch, now, true)
		return *rec, errEnrollOwnerMismatch
	}
	switch rec.State {
	case enrollStatusWaitingUser, enrollStatusApproving, enrollStatusApproved:
		return *rec, nil
	}
	return *rec, errEnrollOwnerMismatch
}

// completeEnroll 入册成功后把申请结清为 enrolled，并带上入册得到的 machineId。
func (r *machineEnrollRegistry) completeEnroll(id, machineID string) {
	r.mu.Lock()
	defer r.unlockAndDeliver()
	rec := r.byID[id]
	if rec == nil || rec.terminal() {
		return
	}
	rec.MachineID = machineID
	r.terminalLocked(rec, enrollStatusEnrolled, "", r.now(), true)
}

// view 按编号读一条申请的现态（纯读：不就地结清过期，卡片投影自己按到期时刻呈现）。非本人视作不存在。
func (r *machineEnrollRegistry) view(owner, id string) (enrollRecord, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec := r.byID[id]
	if rec == nil || rec.Owner != owner {
		return enrollRecord{}, false
	}
	return *rec, true
}

// listPending / listTerminal 列本人仍在等（或正在接入）的卡与保留期内的终态卡（纯读）。
func (r *machineEnrollRegistry) listPending(owner string) []enrollRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []enrollRecord{}
	for _, rec := range r.byID {
		if rec.Owner != owner || rec.terminal() || rec.State == enrollStatusIssued {
			continue
		}
		out = append(out, *rec)
	}
	return out
}

func (r *machineEnrollRegistry) listTerminal(owner string) []enrollRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []enrollRecord{}
	for _, rec := range r.byID {
		if rec.Owner != owner || !rec.terminal() || !rec.hasCard() {
			continue
		}
		out = append(out, *rec)
	}
	return out
}

// sweep 收口一轮过期与保留期：过期申请变 EXPIRED 并经 sink 推终态帧、结清通知。
// 返回这一轮真正过期、且有过卡的申请（调用方据此落审计 machine.enroll_request.expired）。
func (r *machineEnrollRegistry) sweep(ctx context.Context) []enrollRecord {
	r.mu.Lock()
	defer r.unlockAndDeliverContext(ctx)
	return r.sweepLocked(r.now())
}

// sweepExpiredEnrollRequestsContext 是后台那一轮过期收口（schedule_cl.go 的 30 秒作业里调）。
func (a *App) sweepExpiredEnrollRequestsContext(ctx context.Context) {
	if a.enrolls == nil {
		return
	}
	for _, rec := range a.enrolls.sweep(ctx) {
		a.audit.Log(AuditEntry{
			Kind: AuditMachineEnrollRequest, Actor: rec.Owner, SessionID: rec.SessionID, Target: rec.ID,
			Result: "expired", Detail: "host=" + textx.SanitizeForNotify(rec.Hostname, 120),
		})
	}
}

// terminalSink 由 installAccessDecisionSinks 装一次。
func (r *machineEnrollRegistry) setTerminalSinkContext(sink func(context.Context, []enrollRecord)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sink = sink
}

// ── 内部（调用方持锁）──

func (r *machineEnrollRegistry) ownedLocked(owner, id string) *enrollRecord {
	rec := r.byID[id]
	if rec == nil || rec.Owner != owner {
		return nil
	}
	if rec.State == enrollStatusIssued {
		// 还没提交的申请没有卡：网页与 MCP 都当它不存在。
		return nil
	}
	return rec
}

func (r *machineEnrollRegistry) sweepLocked(now time.Time) []enrollRecord {
	var expired []enrollRecord
	for id, rec := range r.byID {
		if rec.terminal() {
			if !rec.ResolvedAt.IsZero() && now.Sub(rec.ResolvedAt) > enrollRecordRetention {
				delete(r.byID, id)
				delete(r.byTicket, rec.ticket)
			}
			continue
		}
		if rec.expired(now) {
			// 还没提交的申请从来没有卡，不能推终态帧，也不留审计（没人看到过这张卡）。
			if rec.State != enrollStatusIssued {
				r.expireLocked(rec, now, true)
				expired = append(expired, *rec)
			} else {
				r.expireLocked(rec, now, false)
			}
			continue
		}
	}
	for key, entry := range r.idem {
		if now.Sub(entry.at) >= enrollIdempotencyWindow {
			delete(r.idem, key)
		}
	}
	return expired
}

// expireLocked 把一条申请置为 EXPIRED；withCard=false（还没提交过）时不进待投递队列。
func (r *machineEnrollRegistry) expireLocked(rec *enrollRecord, now time.Time, withCard bool) {
	r.terminalLocked(rec, enrollStatusExpired, "", now, withCard)
}

func (r *machineEnrollRegistry) terminalLocked(rec *enrollRecord, state, code string, now time.Time, deliver bool) {
	rec.State = state
	rec.Code = code
	if rec.ResolvedAt.IsZero() {
		rec.ResolvedAt = now
	}
	if deliver {
		r.outbox = append(r.outbox, *rec)
	}
}

func (r *machineEnrollRegistry) unlockAndDeliver() {
	r.unlockAndDeliverContext(context.Background())
}

func (r *machineEnrollRegistry) unlockAndDeliverContext(ctx context.Context) {
	out, sink := r.outbox, r.sink
	r.outbox = nil
	r.mu.Unlock()
	if len(out) > 0 && sink != nil {
		sink(ctx, out)
	}
}

// ── 小工具 ──

func newEnrollTicket() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("kite: 无法生成接入凭证: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// enrollDaemonVersionSupported 按语义化版本比 cfg.DaemonVersion（安装脚本要 pin 的电脑端版本）：
// 为空表示安装最新正式版，视为可用；低于 的电脑端不认凭证文件，发出去只会白白过期。
func enrollDaemonVersionSupported(version string) bool {
	version = strings.TrimSpace(version)
	if version == "" {
		return true
	}
	if !strings.HasPrefix(version, "v") {
		version = "v" + version
	}
	if !semver.IsValid(version) {
		return false
	}
	return semver.Compare(version, enrollMinDaemonVersion) >= 0
}

// enrollInstallCommands 拼那台电脑上的安装命令（基址来自配置，不硬编码）。
func enrollInstallCommands(base, ticket string) map[string]string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		base = agenttext.T(agenttext.ZH, "install.base_unset", nil)
	}
	return map[string]string{
		"unix":    "curl -fsSL " + base + "/install | KITE_ENROLL_TICKET=" + ticket + " sh",
		"windows": "$env:KITE_ENROLL_TICKET='" + ticket + "'; irm " + base + "/install.ps1 | iex",
	}
}

// ── MCP：start_machine_enrollment / get_machine_enrollment ──

// enrollOriginFor 记下发起的对话或远程凭据（en_ 卡的 origin）。
func (a *App) enrollOriginFor(ctx context.Context, c agentCredential) accessParty {
	if sid := callerSessionOf(c); sid != "" {
		name := ""
		if s, ok := a.sessions.Get(sid); ok {
			name = strings.TrimSpace(s.Title)
		}
		return accessParty{ID: sid, Name: name, Kind: "session"}
	}
	if strings.HasPrefix(c.ID, "ac_") {
		return a.accessPartyOf(ctx, c.Owner, c.ID)
	}
	return accessParty{ID: c.ID, Name: c.Name, Kind: "agent"}
}

// startMachineEnrollment 是 MCP 的 start_machine_enrollment。
func (a *App) startMachineEnrollment(ctx context.Context, c agentCredential, raw []byte) (any, error) {
	var p struct {
		IdempotencyKey string `json:"idempotencyKey"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil || !textx.Bounded(p.IdempotencyKey, 160) {
		return nil, errors.New("invalid_arguments")
	}
	if a.cfg == nil || !a.cfg.MachineEnrollTickets || a.enrolls == nil {
		return nil, errMachineEnrollDisabled
	}
	if !enrollDaemonVersionSupported(a.cfg.DaemonVersion) {
		return nil, errMachineEnrollDisabled
	}
	owner := strings.TrimSpace(c.Owner)
	if owner == "" {
		return nil, errMachineEnrollDisabled
	}
	origin := a.enrollOriginFor(ctx, c)
	rec, ticket, replayed, err := a.enrolls.issue(owner, origin, callerSessionOf(c), p.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	if !replayed {
		a.audit.Log(AuditEntry{
			Kind: AuditMachineEnrollRequest, Actor: owner, SessionID: rec.SessionID, Target: rec.ID,
			Result: "issued", Detail: "origin=" + origin.Kind + " ticket_ttl=" + enrollTicketTTL.String(),
		})
	}
	out := map[string]any{"requestId": rec.ID, "expiresAt": rec.ExpiresAt}
	if ticket != "" {
		out["ticket"] = ticket
		out["install"] = enrollInstallCommands(a.cfg.InstallBaseURL, ticket)
	}
	return out, nil
}

// getMachineEnrollment 是 MCP 的 get_machine_enrollment：非本账号的编号一律 not_found。
func (a *App) getMachineEnrollment(c agentCredential, raw []byte) (any, error) {
	var p struct {
		RequestID string `json:"requestId"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil || p.RequestID == "" || !textx.Bounded(p.RequestID, 64) {
		return nil, errors.New("invalid_arguments")
	}
	if a.enrolls == nil {
		return nil, errEnrollNotFound
	}
	rec, ok := a.enrolls.view(strings.TrimSpace(c.Owner), p.RequestID)
	if !ok {
		return nil, errEnrollNotFound
	}
	return enrollQueryView(rec, a.enrollNow()), nil
}

// enrollQueryView 是对话查询的投影（的 status 列）。还没提交的申请按「等用户处理」呈现：
// 没有给这个窗口单独的取值，这里不新增状态值。
func enrollQueryView(rec enrollRecord, now time.Time) map[string]any {
	status := rec.State
	if status == enrollStatusIssued {
		status = enrollStatusWaitingUser
	}
	if rec.expired(now) {
		status = enrollStatusExpired
	}
	out := map[string]any{"requestId": rec.ID, "status": status, "expiresAt": rec.ExpiresAt}
	if rec.Code != "" {
		out["code"] = rec.Code
	}
	if rec.Hostname != "" {
		out["hostname"] = rec.Hostname
	}
	if rec.OS != "" {
		out["os"] = rec.OS
	}
	if status == enrollStatusEnrolled && rec.MachineID != "" {
		out["machineId"] = rec.MachineID
	}
	return out
}

// ── 电脑端 → relay ──

type enrollRequestBody struct {
	Ticket      string `json:"ticket"`
	UserCode    string `json:"userCode"`
	ExpiresIn   int    `json:"expiresIn"`
	MachineID   string `json:"machineId"`
	Fingerprint string `json:"fingerprint"`
	Hostname    string `json:"hostname"`
	OS          string `json:"os"`
	Platform    string `json:"platform"`
}

// postEnrollRequest 接电脑端的接入申请：凭证本身就是鉴权，不带登录票。
func (a *App) postEnrollRequest(c *gin.Context) {
	var req enrollRequestBody
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	if a.cfg == nil || !a.cfg.MachineEnrollTickets || a.enrolls == nil {
		// 关停按「凭证无效」处理：电脑端据此改走机器码。
		c.JSON(http.StatusUnauthorized, gin.H{"error": errEnrollTicketInvalid.Error()})
		return
	}
	req.Ticket = strings.TrimSpace(req.Ticket)
	req.UserCode = strings.TrimSpace(req.UserCode)
	if req.Ticket == "" || !textx.Bounded(req.Ticket, enrollTicketMaxLen) ||
		req.UserCode == "" || !textx.Bounded(req.UserCode, enrollUserCodeMaxLen) ||
		!textx.Bounded(req.Hostname, enrollHostnameMaxLen) ||
		!textx.Bounded(req.OS, enrollPlatformMaxLen) ||
		!textx.Bounded(req.Platform, enrollPlatformMaxLen) ||
		!textx.Bounded(req.MachineID, maxIDLen) ||
		!textx.Bounded(req.Fingerprint, maxIDLen) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	rec, created, err := a.enrolls.submit(req.Ticket, req.UserCode, req.ExpiresIn, req.Hostname, req.OS, req.Platform, c.ClientIP(), req.MachineID)
	switch {
	case errors.Is(err, errEnrollTicketInvalid):
		c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		return
	case errors.Is(err, errEnrollTicketUsed):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	case errors.Is(err, errEnrollTicketExpired):
		c.JSON(http.StatusGone, gin.H{"error": err.Error()})
		return
	case err != nil:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
		return
	}
	a.logAudit(c, AuditEntry{
		Kind: AuditMachineEnrollRequest, Actor: rec.Owner, SessionID: rec.SessionID, Target: rec.ID,
		Result: "submitted", Detail: "host=" + textx.SanitizeForNotify(rec.Hostname, 120) + " os=" + textx.SanitizeForNotify(rec.OS, 40),
	})
	if created {
		a.onAccessPendingCreated(rec.Owner, accessEnrollRef(rec.ID))
	}
	c.JSON(http.StatusCreated, gin.H{"requestId": rec.ID, "expiresAt": rec.ExpiresAt})
}

// ── 网页 → relay（三条，本人登录票）──

// enrollCardUser 判这次请求是不是用户本人的网页登录（卡上按钮只能由本人点；委托票与远程凭据不行）。
func (a *App) enrollCardUser(c *gin.Context) (string, bool) {
	actor := strings.TrimSpace(webActor(c))
	if !a.isUserWebSession(c) || actor == "" {
		return "", false
	}
	return actor, true
}

func (a *App) postEnrollRequestApprove(c *gin.Context) {
	actor, ok := a.enrollCardUser(c)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	a.approveEnrollRequest(c, actor, strings.TrimSpace(c.Param("id")))
}

// approveEnrollRequest 置为正在接入并回机器码；返回没办成时的码，办成回空串。网页与应用同一段。
func (a *App) approveEnrollRequest(c *gin.Context, actor, id string) string {
	rec, err := a.enrolls.approve(actor, id)
	switch {
	case errors.Is(err, errEnrollNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return errEnrollNotFound.Error()
	case errors.Is(err, errEnrollDecisionSettled):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return err.Error()
	case err != nil:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
		return "request_unavailable"
	}
	a.logAudit(c, AuditEntry{Kind: AuditMachineEnrollRequest, Actor: actor, SessionID: rec.SessionID, Target: rec.ID, Result: "approved", Detail: "host=" + textx.SanitizeForNotify(rec.Hostname, 120)})
	a.pushEnrollDecision(rec.Owner, rec.ID)
	c.JSON(http.StatusOK, gin.H{
		"userCode": rec.UserCode,
		"expect": gin.H{
			"clientId":     legacyDaemonClient,
			"legalProduct": enrollKiteLegalProduct,
		},
		"machine": gin.H{"hostname": rec.Hostname, "os": rec.OS, "platform": rec.Platform},
	})
	return ""
}

func (a *App) postEnrollRequestReject(c *gin.Context) {
	actor, ok := a.enrollCardUser(c)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	a.rejectEnrollRequest(c, actor, strings.TrimSpace(c.Param("id")))
}

func (a *App) rejectEnrollRequest(c *gin.Context, actor, id string) {
	rec, err := a.enrolls.reject(actor, id)
	switch {
	case errors.Is(err, errEnrollNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	case errors.Is(err, errEnrollDecisionSettled):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	case err != nil:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
		return
	}
	a.logAudit(c, AuditEntry{Kind: AuditMachineEnrollRequest, Actor: actor, SessionID: rec.SessionID, Target: rec.ID, Result: "rejected", Detail: "host=" + textx.SanitizeForNotify(rec.Hostname, 120)})
	c.JSON(http.StatusOK, gin.H{"userCode": rec.UserCode})
}

func (a *App) postEnrollRequestOutcome(c *gin.Context) {
	actor, ok := a.enrollCardUser(c)
	// 应用里同意的由应用回报结果：只是回报，不要确认票。
	if !ok && a.appCardAnswering(c) {
		actor, ok = webActor(c), true
		if a.denyDemoCard(c, actor, accessEnrollPrefix+c.Param("id")) {
			return
		}
	}
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	var req struct {
		Result string `json:"result"`
		Code   string `json:"code"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	req.Result = strings.TrimSpace(req.Result)
	req.Code = strings.TrimSpace(req.Code)
	if req.Result != enrollOutcomeApproved && req.Result != enrollOutcomeFailed {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	if req.Result == enrollOutcomeApproved {
		req.Code = ""
	}
	if req.Code != "" && !enrollFailureCodes[req.Code] {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	rec, err := a.enrolls.outcome(actor, strings.TrimSpace(c.Param("id")), req.Result, req.Code)
	switch {
	case errors.Is(err, errEnrollNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	case errors.Is(err, errEnrollDecisionSettled):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	case err != nil:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
		return
	}
	result := "approved"
	detail := "host=" + textx.SanitizeForNotify(rec.Hostname, 120)
	if req.Result == enrollOutcomeFailed {
		result = "failed"
		if req.Code != "" {
			detail += " code=" + req.Code
		}
	}
	a.logAudit(c, AuditEntry{Kind: AuditMachineEnrollRequest, Actor: actor, SessionID: rec.SessionID, Target: rec.ID, Result: result, Detail: detail})
	if !rec.terminal() {
		a.pushEnrollDecision(rec.Owner, rec.ID)
	}
	c.Status(http.StatusNoContent)
}
