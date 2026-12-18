package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/wire"
)

var errDeliveryConflict = errors.New("delivery_conflict")
var errDraftConflict = errors.New("draft_conflict")
var errDeliveryQueueFull = errors.New("delivery_queue_full")

// errAnswerTaken：对同一个提问的答复，别的入口抢先了。
var errAnswerTaken = errors.New("answer_taken")

type sessionDraft struct {
	Text       string `json:"text"`
	Rev        uint64 `json:"rev"`
	DeliveryID string `json:"deliveryId"`
	ClientID   string `json:"clientId"`
	// RestoredFrom：草稿里这段话是从哪条没送到的记录放回来的（送达编号）。随草稿存在服务端，刷新、换设备都还在；
	// 草稿被送出（受理）或写成别的内容时清掉。
	RestoredFrom string `json:"restoredFrom"`
	// Mentions：草稿正文里的 @ 提到电脑，按位置记（正文第 start..end 个字是「@名字」），随草稿存服务端，刷新、换设备都在。
	// 正文照常存用户看到的样子（@名字），占位只在送出那一刻由网页生成。
	Mentions  []draftMention `json:"mentions"`
	UpdatedAt time.Time      `json:"updatedAt"`
}

type sessionDraftSummary struct {
	SessionID string    `json:"sessionId"`
	Rev       uint64    `json:"rev"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// draftMention 是草稿里的一次 @ 提到电脑。start/end 是正文里的字符位置（按 UTF-16 码元，与网页字符串下标一致）。
type draftMention struct {
	Start     int    `json:"start"`
	End       int    `json:"end"`
	MachineID string `json:"machineId"`
	Label     string `json:"label"`
}

// 草稿里最多存这么多处提到；超出的网页只当普通文字。
const maxDraftMentions = 64

// draftMentionsOK 校验网页传来的引用列表：个数、位置、编号形态、名字长度；不查机器归属（送出时才核）。
func draftMentionsOK(ms []draftMention, textUTF16Len int) bool {
	if len(ms) > maxDraftMentions {
		return false
	}
	prevEnd := 0
	for _, m := range ms {
		if m.Start < prevEnd || m.End <= m.Start || m.End > textUTF16Len || m.MachineID == "" || len(m.MachineID) > 160 ||
			!mentionMachineIDRE.MatchString(m.MachineID) || m.Label == "" || len(m.Label) > 400 || strings.ContainsAny(m.Label, "{}|\x00\r\n") {
			return false
		}
		prevEnd = m.End
	}
	return true
}

func mentionsColumn(ms []draftMention) any {
	if len(ms) == 0 {
		return nil
	}
	b, err := json.Marshal(ms)
	if err != nil {
		return nil
	}
	return string(b)
}

type sessionDelivery struct {
	// AnswerShown 与答复正文一同持久化、替换和清理；不从题面反推。
	AnswerShown      string     `json:"answerShown,omitempty"`
	Owner            string     `json:"sender"`
	Recipient        string     `json:"-"`
	SessionID        string     `json:"sessionId"`
	DeliveryID       string     `json:"deliveryId"`
	Source           string     `json:"source"`
	TextHash         string     `json:"-"`
	TextLength       int        `json:"-"`
	Text             string     `json:"text"`
	State            string     `json:"state"`
	Outcome          string     `json:"outcome"`
	Reason           string     `json:"reason,omitempty"`
	WhenBusy         string     `json:"whenBusy,omitempty"`
	OnQuestion       string     `json:"onQuestion,omitempty"`
	Revision         uint64     `json:"-"`
	InitialRequestID string     `json:"-"`
	InitialMachineID string     `json:"-"`
	InitialLegacy    bool       `json:"-"`
	InitialSeq       int        `json:"-"`
	Initial          bool       `json:"initial,omitempty"`
	WaitingSince     *time.Time `json:"waitingSince,omitempty"`
	Attempt          int        `json:"attempt,omitempty"`
	BlockedBy        string     `json:"blockedBy,omitempty"`
	Via              string     `json:"-"`
	Generation       string     `json:"-"`
	DraftRev         *uint64    `json:"draftRev,omitempty"`
	Attempts         uint       `json:"attempts"`
	// Replaces：这次发送是对哪条没送到的记录的重发（送达编号）。只在创建时用：同一事务里把那条旧记录标成「已被替换」。
	Replaces string `json:"-"`
	// Origin 说明谁发起了这次发送：提示只给 kind=page 且 pageId 是本页的那一次；智能体与系统发起的不弹给用户。
	Origin                    *wire.DeliveryOrigin     `json:"origin,omitempty"`
	Attachments               []wire.DeliverAttachment `json:"attachments,omitempty"`
	FailedAttachments         []wire.AttachmentFailure `json:"failedAttachments,omitempty"`
	StagedAttachmentIDs       []string                 `json:"-"`
	StagedAttachmentsResolved bool                     `json:"-"`
	StagedResolvedAt          *time.Time               `json:"-"`
	// MentionText：用户输入的原文，含 {{kite:machine:…}} 占位；只在正文含占位时有值。Text 是展开后（智能体收到的）形态，
	// 成功终态后会被清掉；成功记录的原文保留，失败原文遵守 keepsFailedText，对话回显配上这条送达时附给气泡画「@名字」高亮。
	MentionText string `json:"mentionText,omitempty"`
	// FromName / FromRole 是对外时按来源会话补的可读身份（见 session_delivery_sender.go），不落库。
	FromName  string    `json:"fromName,omitempty"`
	FromRole  string    `json:"fromRole,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
	// SentAt 是这条被交给送达入口的时刻，只在创建时写一次；对话里本机气泡按它排位。CreatedAt 仍是首次受理时刻（一小时截止的起点）。
	// 升级前的旧行与超时结案行没有它。
	SentAt *time.Time `json:"sentAt,omitempty"`
	// WrittenAt records the first written receipt on every carrier; withdrawal age starts here.
	WrittenAt      *time.Time `json:"writtenAt,omitempty"`
	InitialReadyAt *time.Time `json:"-"`
	// AcceptedAt 只在创建时用：首次受理的时刻（暂存那一刻）。非零就用它当 CreatedAt，一小时截止从它起算。
	AcceptedAt time.Time `json:"-"`
	// exclusive：创建时同一会话里别的发送者已有同编号的行，就当别人先到了，回 errAnswerTaken；自己重试同一条仍走幂等。
	exclusive       bool
	startClaimed    bool
	withdrawStatus  string
	withdrawReceipt string
}

// All mutations, including delivered+CAS clear, have a single repository owner.
// The mutex is only for the memory backend. MySQL uses transactions and row locks.
type sessionDeliveryStore struct {
	db         *sql.DB
	now        func() time.Time
	mu         sync.Mutex
	drafts     map[string]sessionDraft
	deliveries map[string]sessionDelivery
}

func newSessionDeliveryStore(db *sql.DB) *sessionDeliveryStore {
	return &sessionDeliveryStore{db: db, drafts: map[string]sessionDraft{}, deliveries: map[string]sessionDelivery{}}
}
func deliveryScope(owner, sid string) string   { return owner + "\x00" + sid }
func deliveryKey(owner, sid, id string) string { return deliveryScope(owner, sid) + "\x00" + id }
func deliveryHash(text string) string {
	h := sha256.Sum256([]byte(text))
	return hex.EncodeToString(h[:])
}
func deliveryPending(d sessionDelivery) bool { return d.State == "pending" || d.State == "inflight" }
func scanDraft(row interface{ Scan(...any) error }) (d sessionDraft, err error) {
	var mentions sql.NullString
	if err = row.Scan(&d.Text, &d.Rev, &d.DeliveryID, &d.ClientID, &d.RestoredFrom, &mentions, &d.UpdatedAt); err != nil {
		return
	}
	if mentions.Valid && mentions.String != "" {
		err = json.Unmarshal([]byte(mentions.String), &d.Mentions)
	}
	return
}
func (s *sessionDeliveryStore) draft(ctx context.Context, owner, sid string) (sessionDraft, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.drafts[deliveryScope(owner, sid)], nil
	}
	d, err := scanDraft(s.db.QueryRowContext(ctx, `SELECT text,rev,delivery_id,client_id,restored_from,mentions,updated_at FROM session_drafts WHERE owner=? AND session_id=?`, owner, sid))
	if errors.Is(err, sql.ErrNoRows) {
		return sessionDraft{}, nil
	}
	return d, err
}

func (s *sessionDeliveryStore) nonBlankDrafts(ctx context.Context, owner string) ([]sessionDraftSummary, error) {
	out := []sessionDraftSummary{}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		prefix := owner + "\x00"
		for key, draft := range s.drafts {
			if strings.HasPrefix(key, prefix) && strings.Trim(draft.Text, " ") != "" {
				out = append(out, sessionDraftSummary{SessionID: strings.TrimPrefix(key, prefix), Rev: draft.Rev, UpdatedAt: draft.UpdatedAt})
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].SessionID < out[j].SessionID })
		if len(out) > 500 {
			out = out[:500]
		}
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT session_id,rev,updated_at FROM session_drafts WHERE owner=? AND CHAR_LENGTH(TRIM(text))>0 ORDER BY session_id LIMIT 500`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var d sessionDraftSummary
		if err := rows.Scan(&d.SessionID, &d.Rev, &d.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
func (s *sessionDeliveryStore) putDraft(ctx context.Context, owner, sid string, want sessionDraft, expected uint64) (sessionDraft, error) {
	want.Rev = expected + 1
	want.UpdatedAt = s.timeNow().UTC()
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		k := deliveryScope(owner, sid)
		cur := s.drafts[k]
		if cur.Rev != expected {
			return cur, errDraftConflict
		}
		s.drafts[k] = want
		return want, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return sessionDraft{}, err
	}
	defer func() { _ = tx.Rollback() }()
	// Inserting the zero row serializes concurrent first writes too, including MySQL 8.0.13.
	_, err = tx.ExecContext(ctx, `INSERT INTO session_drafts(owner,session_id,text,rev,updated_at) VALUES(?,?,'',0,?) ON DUPLICATE KEY UPDATE owner=owner`, owner, sid, want.UpdatedAt)
	if err != nil {
		return sessionDraft{}, err
	}
	cur, err := scanDraft(tx.QueryRowContext(ctx, `SELECT text,rev,delivery_id,client_id,restored_from,mentions,updated_at FROM session_drafts WHERE owner=? AND session_id=? FOR UPDATE`, owner, sid))
	if err != nil {
		return cur, err
	}
	if cur.Rev != expected {
		return cur, errDraftConflict
	}
	_, err = tx.ExecContext(ctx, `UPDATE session_drafts SET text=?,rev=?,delivery_id=?,client_id=?,restored_from=?,mentions=?,updated_at=? WHERE owner=? AND session_id=?`, want.Text, want.Rev, want.DeliveryID, want.ClientID, want.RestoredFrom, mentionsColumn(want.Mentions), want.UpdatedAt, owner, sid)
	if err != nil {
		return cur, err
	}
	return want, tx.Commit()
}

const deliveryColumns = `owner,recipient,session_id,delivery_id,source,text_hash,text_length,text,state,outcome,reason,generation,draft_rev,attempts,origin_kind,origin_page,origin_request,origin_session,attachments,mention_text,created_at,updated_at,written_at,answer_shown,on_question,initial_delivery,waiting_since,delivery_attempt,blocked_by,delivery_via,initial_seq,delivery_revision,initial_legacy,when_busy,initial_request_id,initial_machine_id,failed_attachments,staged_attachment_ids,staged_attachments_resolved,staged_resolved_at,sent_at,initial_ready_at`

func scanDelivery(row interface{ Scan(...any) error }) (d sessionDelivery, err error) {
	var kind, page, request, session string
	var atts, mention, shown, failures, stagedIDs sql.NullString
	var written, waiting, resolved, sent, initialReady sql.NullTime
	var seq sql.NullInt64
	err = row.Scan(&d.Owner, &d.Recipient, &d.SessionID, &d.DeliveryID, &d.Source, &d.TextHash, &d.TextLength, &d.Text, &d.State, &d.Outcome, &d.Reason, &d.Generation, &d.DraftRev, &d.Attempts, &kind, &page, &request, &session, &atts, &mention, &d.CreatedAt, &d.UpdatedAt, &written, &shown, &d.OnQuestion, &d.Initial, &waiting, &d.Attempt, &d.BlockedBy, &d.Via, &seq, &d.Revision, &d.InitialLegacy, &d.WhenBusy, &d.InitialRequestID, &d.InitialMachineID, &failures, &stagedIDs, &d.StagedAttachmentsResolved, &resolved, &sent, &initialReady)
	if err != nil {
		return
	}
	if written.Valid {
		t := written.Time
		d.WrittenAt = &t
	}
	if seq.Valid {
		d.InitialSeq = int(seq.Int64)
	}
	if resolved.Valid {
		t := resolved.Time
		d.StagedResolvedAt = &t
	}
	if sent.Valid {
		t := sent.Time
		d.SentAt = &t
	}
	if initialReady.Valid {
		t := initialReady.Time
		d.InitialReadyAt = &t
	}
	if waiting.Valid {
		t := waiting.Time
		d.WaitingSince = &t
	}
	d.MentionText = mention.String
	d.AnswerShown = shown.String
	if kind != "" {
		d.Origin = &wire.DeliveryOrigin{Kind: kind, PageID: page, RequestID: request, SessionID: session}
	}
	if atts.Valid && atts.String != "" {
		err = json.Unmarshal([]byte(atts.String), &d.Attachments)
	}
	if err == nil && failures.Valid && failures.String != "" {
		err = json.Unmarshal([]byte(failures.String), &d.FailedAttachments)
	}
	if err == nil && stagedIDs.Valid && stagedIDs.String != "" {
		err = json.Unmarshal([]byte(stagedIDs.String), &d.StagedAttachmentIDs)
	}
	return
}

// deliveryOriginColumns / deliveryAttachmentsJSON 把内存里的来源与附件摊平成存储列。
func deliveryOriginColumns(d sessionDelivery) (kind, page, request, session string) {
	if d.Origin == nil {
		return "", "", "", ""
	}
	return d.Origin.Kind, d.Origin.PageID, d.Origin.RequestID, d.Origin.SessionID
}
func deliveryAttachmentsJSON(d sessionDelivery) (any, error) {
	if len(d.Attachments) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(d.Attachments)
	return string(b), err
}

// deliveryMentionColumn：没有占位时存 NULL，不存空串。
func stagedAttachmentIDsColumn(d sessionDelivery) any {
	if len(d.StagedAttachmentIDs) == 0 {
		return nil
	}
	b, _ := json.Marshal(d.StagedAttachmentIDs)
	return string(b)
}

func failedAttachmentsColumn(d sessionDelivery) (any, error) {
	if len(d.FailedAttachments) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(d.FailedAttachments)
	return string(b), err
}

func deliveryMentionColumn(d sessionDelivery) any {
	if d.MentionText == "" {
		return nil
	}
	return d.MentionText
}
func answerShownColumn(d sessionDelivery) any {
	if d.AnswerShown == "" {
		return nil
	}
	return d.AnswerShown
}

func initialSeqColumn(d sessionDelivery) any {
	if d.Initial {
		return d.InitialSeq
	}
	return nil
}

func sameAttachments(a, b []wire.DeliverAttachment) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Path != b[i].Path {
			return false
		}
	}
	return true
}
func sameDelivery(a, b sessionDelivery) bool {
	return slices.Equal(a.StagedAttachmentIDs, b.StagedAttachmentIDs) && a.WhenBusy == b.WhenBusy && a.OnQuestion == b.OnQuestion && a.Initial == b.Initial && a.InitialLegacy == b.InitialLegacy && a.Recipient == b.Recipient && a.TextHash == b.TextHash && a.TextLength == b.TextLength && a.Source == b.Source && a.AnswerShown == b.AnswerShown && a.MentionText == b.MentionText && sameAttachments(a.Attachments, b.Attachments) && (a.DraftRev == nil && b.DraftRev == nil || a.DraftRev != nil && b.DraftRev != nil && *a.DraftRev == *b.DraftRev)
}

// sessionDeliveryFailedTextKeep：没送到的话在送达记录里最长留多久。留着是为了刷新页面后还能连正文画出失败的气泡，
// 由用户重发（带 replaces）或丢弃；到期由周期扫描（purgeExpiredFailedText）主动清掉正文。
const sessionDeliveryFailedTextKeep = 7 * 24 * time.Hour

// 已被替换 / 已丢弃的失败记录：状态 replaced，正文清空，列表不再返回，也不可重试。
const (
	deliveryStateReplaced   = "replaced"
	deliveryReasonReplaced  = "replaced"
	deliveryReasonDiscarded = "discarded"
)

// errDeliveryNotFailed：要丢弃 / 要替换的那条不是「没送到」的记录（还在路上、已送达，或不存在）。
var errDeliveryNotFailed = errors.New("delivery_not_failed")

// errDeliveryAlreadyResent：replaces 指向的那条已经不是「没送到」了——已被重发 / 丢弃，或原来那次其实还在路上、已送达。
// 再受理这一条就是把同一句话发第二遍，所以整笔回滚。指向不存在的编号不算，照常忽略。
var errDeliveryAlreadyResent = errors.New("delivery_already_resent")

// clearDraftRestoredLocked：某条失败记录被重发后，草稿若还记着它是放回来的来源，就解除；
// 草稿正文还和那条记录一模一样（另一台设备放回来、没改过），正文一并清，免得再按一次发送变成普通发送→重复。内存后端，调用方持有 s.mu。
func (s *sessionDeliveryStore) clearDraftRestoredLocked(owner, sid, id, oldText string, now time.Time) {
	dk := deliveryScope(owner, sid)
	cur, ok := s.drafts[dk]
	if !ok || cur.RestoredFrom != id {
		return
	}
	cur.RestoredFrom = ""
	if oldText != "" && cur.Text == oldText {
		cur.Text, cur.DeliveryID, cur.Mentions = "", "", nil
		cur.Rev++
		cur.UpdatedAt = now
	}
	s.drafts[dk] = cur
}

func clearDraftRestoredTx(ctx context.Context, tx *sql.Tx, owner, sid, id, oldText string, now time.Time) error {
	if oldText != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE session_drafts SET text='',delivery_id='',restored_from='',mentions=NULL,rev=rev+1,updated_at=? WHERE owner=? AND session_id=? AND restored_from=? AND text=?`, now, owner, sid, id, oldText); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE session_drafts SET restored_from='' WHERE owner=? AND session_id=? AND restored_from=?`, owner, sid, id)
	return err
}

// Preserve failed user messages and conversation-origin communications for sender recovery.
// Revoked access still removes the original body.
func keepsFailedText(d sessionDelivery) bool {
	return d.State == "failed" && (d.Source == "web" || d.Source == wire.DeliverSourceAskReply || d.Source == "mcp" && d.Origin != nil && d.Origin.Kind == wire.OriginSession) && d.Reason != "permission_revoked"
}

// Unconfirmed user messages keep the same recovery body and retention as failures.
func keepsUnconfirmedText(d sessionDelivery) bool {
	return notConfirmedRow(d) && (d.Source == "web" || d.Source == wire.DeliverSourceAskReply || d.Source == "mcp" && d.Origin != nil && d.Origin.Kind == wire.OriginSession) && d.Reason != "permission_revoked"
}

// A DSH ACP written receipt is provisional. WrittenAt is also populated for
// legacy initial delivery, so a known carrier must override that fallback hint.
// Retained failed/unconfirmed bodies are swept after sessionDeliveryFailedTextKeep.
func keepsDeliveryText(d sessionDelivery, dsh ...bool) bool {
	isDSH := d.WrittenAt != nil
	if len(dsh) > 0 {
		isDSH = dsh[0]
	}
	return deliveryPending(d) || keepsFailedText(d) || keepsUnconfirmedText(d) || d.Source == wire.DeliverSourceAskReply ||
		(d.State == "done" && (d.Outcome == wire.DeliverWritten || isDSH && d.Outcome != wire.DeliverDelivered))
}

// replaceFailedLocked 把一条没送到的记录标成已被替换（或已丢弃）并清掉正文。只动 state=failed 的那一条，
// 找不到或不是失败态返回 false。调用方持有 s.mu（内存后端）。
func (s *sessionDeliveryStore) replaceFailedLocked(owner, sid, id, reason string, now time.Time, uncertainToo ...bool) bool {
	k := deliveryKey(owner, sid, id)
	old, ok := s.deliveries[k]
	if !ok || !(old.State == "failed" || len(uncertainToo) > 0 && uncertainToo[0] && notConfirmedRow(old)) {
		return false
	}
	if old.Reason == deliveryReasonProvisional {
		reason = deliveryReasonReplacedPro
	}
	old.AnswerShown = ""
	old.State, old.Reason, old.Text, old.MentionText, old.UpdatedAt = deliveryStateReplaced, reason, "", "", now
	s.deliveries[k] = old
	return true
}

// notConfirmedRow：可能已发出、没能确认的行（终态 done，结果 not_confirmed）。
func notConfirmedRow(d sessionDelivery) bool {
	return d.State == "done" && d.Outcome == wire.DeliverNotConfirmed
}

// resendableTarget accepts failed rows and unconfirmed user-origin messages.
func resendableTarget(d, target sessionDelivery) bool {
	return target.State == "failed" || keepsUnconfirmedText(sessionDelivery{State: target.State, Outcome: target.Outcome, Source: d.Source, Origin: d.Origin})
}

func replaceFailedTx(ctx context.Context, tx *sql.Tx, owner, sid, id, reason string, now time.Time, uncertainToo ...bool) (bool, error) {
	// 暂定超时的行被顶替时留一个记号：迟到的回执仍要把它的结果更新为真实结果（只更新，不再展示）。
	cond := `state='failed'`
	if len(uncertainToo) > 0 && uncertainToo[0] {
		cond = `(state='failed' OR (state='done' AND outcome='` + wire.DeliverNotConfirmed + `'))`
	}
	res, err := tx.ExecContext(ctx, `UPDATE session_deliveries SET state=?,reason=IF(reason=?,?,?),text='',mention_text=NULL,answer_shown=NULL,updated_at=? WHERE owner=? AND session_id=? AND delivery_id=? AND `+cond, deliveryStateReplaced, deliveryReasonProvisional, deliveryReasonReplacedPro, reason, now, owner, sid, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// discard：用户不要这条没送到的话了。清掉正文、不再出现在列表里；不是失败态的记录不动。
func (s *sessionDeliveryStore) discard(ctx context.Context, owner, sid, id string) error {
	now := s.timeNow().UTC()
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.replaceFailedLocked(owner, sid, id, deliveryReasonDiscarded, now, true) {
			return errDeliveryNotFailed
		}
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ok, err := replaceFailedTx(ctx, tx, owner, sid, id, deliveryReasonDiscarded, now, true)
	if err != nil {
		return err
	}
	if !ok {
		return errDeliveryNotFailed
	}
	// 草稿里若正放着这条的话，关联一并解除（正文是用户自己的草稿，留着）。
	if _, err = tx.ExecContext(ctx, `UPDATE session_drafts SET restored_from='' WHERE owner=? AND session_id=? AND restored_from=?`, owner, sid, id); err != nil {
		return err
	}
	return tx.Commit()
}

// purgeExpiredFailedText 清掉超期的失败正文及 done/written、done/not_confirmed 的待确认正文。
// delivered 行不动；只清正文，不改记录事实。每次最多 limit 条，返回清了几条。
func (s *sessionDeliveryStore) purgeExpiredFailedText(ctx context.Context, limit int) (int, error) {
	cutoff := s.timeNow().UTC().Add(-sessionDeliveryFailedTextKeep)
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		n := 0
		for k, d := range s.deliveries {
			if n >= limit {
				break
			}
			if (d.State == "failed" || d.State == "done" && (d.Outcome == wire.DeliverWritten || d.Outcome == wire.DeliverNotConfirmed)) && (d.Text != "" || d.MentionText != "" || d.AnswerShown != "") && d.UpdatedAt.Before(cutoff) {
				d.Text, d.MentionText, d.AnswerShown = "", "", ""
				s.deliveries[k] = d
				n++
			}
		}
		return n, nil
	}
	res, err := s.db.ExecContext(ctx, `UPDATE session_deliveries SET text='',mention_text=NULL,answer_shown=NULL WHERE (state='failed' OR (state='done' AND outcome IN (?,?))) AND (text<>'' OR mention_text IS NOT NULL OR answer_shown IS NOT NULL) AND updated_at<? LIMIT ?`, wire.DeliverWritten, wire.DeliverNotConfirmed, cutoff, limit)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

func (s *sessionDeliveryStore) create(ctx context.Context, d sessionDelivery) (sessionDelivery, error) {
	if d.WhenBusy == "" {
		d.WhenBusy = "queue"
	}
	if d.Initial {
		d.InitialSeq = 1
	}
	if d.Recipient == "" {
		d.Recipient = d.Owner
	}
	d.TextHash = deliveryHash(d.Text)
	d.TextLength = len(d.Text)
	d.State = "pending"
	d.CreatedAt = s.timeNow().UTC()
	d.UpdatedAt = d.CreatedAt
	sent := d.CreatedAt
	d.SentAt = &sent
	// 首次受理的时刻一路继承：一小时截止从它算，不从这一行建出来的时刻算。
	if !d.AcceptedAt.IsZero() && d.AcceptedAt.Before(d.CreatedAt) {
		d.CreatedAt = d.AcceptedAt.UTC()
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		k := deliveryKey(d.Owner, d.SessionID, d.DeliveryID)
		if d.Initial {
			for _, row := range s.deliveries {
				if row.SessionID == d.SessionID && deliveryKey(row.Owner, row.SessionID, row.DeliveryID) != k {
					return d, errDeliveryConflict
				}
			}
		}
		if d.exclusive {
			for _, old := range s.deliveries {
				if old.SessionID == d.SessionID && old.DeliveryID == d.DeliveryID && old.Owner != d.Owner {
					return old, errAnswerTaken
				}
			}
		}
		if old, ok := s.deliveries[k]; ok {
			if !sameDelivery(old, d) {
				return old, errDeliveryConflict
			}
			return old, nil
		}
		replacing := d.Replaces != "" && d.Replaces != d.DeliveryID
		var oldText string
		var replacementTarget sessionDelivery
		if replacing {
			if target, ok := s.deliveries[deliveryKey(d.Owner, d.SessionID, d.Replaces)]; ok {
				if !resendableTarget(d, target) {
					return sessionDelivery{}, errDeliveryAlreadyResent
				}
				oldText, replacementTarget = target.Text, target
			}
		}
		n := 0
		for _, old := range s.deliveries {
			if old.SessionID == d.SessionID && deliveryPending(old) {
				n++
			}
		}
		if n >= 64 {
			return sessionDelivery{}, errDeliveryQueueFull
		}
		s.deliveries[k] = d
		if replacing {
			s.replaceFailedLocked(d.Owner, d.SessionID, d.Replaces, deliveryReasonReplaced, d.CreatedAt, resendableTarget(d, replacementTarget))
			s.clearDraftRestoredLocked(d.Owner, d.SessionID, d.Replaces, oldText, d.CreatedAt)
		}
		return d, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return d, err
	}
	defer func() { _ = tx.Rollback() }()
	d, err = createSessionDeliveryTx(ctx, tx, d)
	if err != nil {
		return d, err
	}
	return d, tx.Commit()
}

// createSessionDeliveryTx uses the same queue admission and idempotency rules
// when another durable fact must commit together with the delivery.
func createSessionDeliveryTx(ctx context.Context, tx *sql.Tx, d sessionDelivery) (sessionDelivery, error) {
	var err error
	// Lock the existing parent session so queue admission is atomic across relay processes.
	if !d.Initial {
		err = lockDeliverySessionCL(ctx, tx, d.SessionID)
		if err != nil {
			return d, err
		}
	} else {
		var n int
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_deliveries WHERE session_id=? AND NOT (owner=? AND delivery_id=?)`, d.SessionID, d.Owner, d.DeliveryID).Scan(&n); err != nil {
			return d, err
		}
		if n != 0 || d.InitialSeq != 1 {
			return d, errDeliveryConflict
		}
	}
	if d.exclusive {
		// 会话行已锁，同一会话的受理串行；别的发送者对同编号已有一行就是别人先到（自己重试同一条走下面的幂等路径）。
		var taken int
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_deliveries WHERE session_id=? AND delivery_id=? AND owner<>?`, d.SessionID, d.DeliveryID, d.Owner).Scan(&taken); err != nil {
			return d, err
		}
		if taken > 0 {
			return d, errAnswerTaken
		}
	}
	old, err := scanDelivery(tx.QueryRowContext(ctx, `SELECT `+deliveryColumns+` FROM session_deliveries WHERE owner=? AND session_id=? AND delivery_id=?`, d.Owner, d.SessionID, d.DeliveryID))
	if err == nil {
		if !sameDelivery(old, d) {
			return old, errDeliveryConflict
		}
		return old, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return d, err
	}
	// 先看 replaces 指的那条（会话行已锁，同一会话的发送串行）：已不是失败态就是同一条被消费第二次，整笔回滚。
	replacing := d.Replaces != "" && d.Replaces != d.DeliveryID
	var oldText string
	var replacementTarget sessionDelivery
	if replacing {
		var st, oc string
		switch err = tx.QueryRowContext(ctx, `SELECT state,outcome,text FROM session_deliveries WHERE owner=? AND session_id=? AND delivery_id=? FOR UPDATE`, d.Owner, d.SessionID, d.Replaces).Scan(&st, &oc, &oldText); {
		case err == nil:
			replacementTarget = sessionDelivery{State: st, Outcome: oc}
			if !resendableTarget(d, replacementTarget) {
				return sessionDelivery{}, errDeliveryAlreadyResent
			}
		case errors.Is(err, sql.ErrNoRows):
		default:
			return d, err
		}
	}
	var count int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_deliveries WHERE session_id=? AND state IN ('pending','inflight')`, d.SessionID).Scan(&count); err != nil {
		return d, err
	}
	if count >= 64 {
		return d, errDeliveryQueueFull
	}
	kind, page, request, session := deliveryOriginColumns(d)
	atts, err := deliveryAttachmentsJSON(d)
	if err != nil {
		return d, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO session_deliveries (`+deliveryColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,NULL,?,?,NULL,?,NULL)`, d.Owner, d.Recipient, d.SessionID, d.DeliveryID, d.Source, d.TextHash, d.TextLength, d.Text, d.State, d.Outcome, d.Reason, d.Generation, d.DraftRev, d.Attempts, kind, page, request, session, atts, deliveryMentionColumn(d), d.CreatedAt, d.UpdatedAt, writtenAtColumn(d.WrittenAt), answerShownColumn(d), d.OnQuestion, d.Initial, writtenAtColumn(d.WaitingSince), d.Attempt, d.BlockedBy, d.Via, initialSeqColumn(d), d.Revision, d.InitialLegacy, d.WhenBusy, d.InitialRequestID, d.InitialMachineID, stagedAttachmentIDsColumn(d), d.StagedAttachmentsResolved, writtenAtColumn(d.SentAt))
	if err != nil {
		return d, err
	}
	// 这次发送是对某条没送到的记录的重发（按送达编号，不看正文是否相同）：同一事务里把那条标成已被替换并清掉正文。
	if replacing {
		if _, err = replaceFailedTx(ctx, tx, d.Owner, d.SessionID, d.Replaces, deliveryReasonReplaced, d.CreatedAt, resendableTarget(d, replacementTarget)); err != nil {
			return d, err
		}
		if err = clearDraftRestoredTx(ctx, tx, d.Owner, d.SessionID, d.Replaces, oldText, d.CreatedAt); err != nil {
			return d, err
		}
	}
	return d, nil
}
func (s *sessionDeliveryStore) list(ctx context.Context, owner, sid string, pending bool) ([]sessionDelivery, error) {
	out := []sessionDelivery{}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, d := range s.deliveries {
			if (owner == "" || d.Owner == owner) && (sid == "" || d.SessionID == sid) && (!pending || deliveryPending(d)) && d.State != deliveryStateReplaced {
				out = append(out, d)
			}
		}
		sort.Slice(out, func(i, j int) bool {
			if !pending && deliveryPending(out[i]) != deliveryPending(out[j]) {
				return deliveryPending(out[i])
			}
			if out[i].CreatedAt.Equal(out[j].CreatedAt) {
				if out[i].DeliveryID == out[j].DeliveryID {
					return out[i].Owner < out[j].Owner
				}
				return out[i].DeliveryID < out[j].DeliveryID
			}
			if pending {
				return out[i].CreatedAt.Before(out[j].CreatedAt)
			}
			return out[i].CreatedAt.After(out[j].CreatedAt)
		})
		if len(out) > 500 {
			out = out[:500]
		}
		return out, nil
	}
	q := `SELECT ` + deliveryColumns + ` FROM session_deliveries WHERE state<>'` + deliveryStateReplaced + `'`
	args := []any{}
	if owner != "" {
		q += ` AND owner=?`
		args = append(args, owner)
	}
	if sid != "" {
		q += ` AND session_id=?`
		args = append(args, sid)
	}
	if pending {
		q += ` AND state IN ('pending','inflight')`
	}
	if pending {
		q += ` ORDER BY created_at,delivery_id,owner LIMIT 500`
	} else {
		q += ` ORDER BY (state IN ('pending','inflight')) DESC,created_at DESC,delivery_id,owner LIMIT 500`
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
func (s *sessionDeliveryStore) update(ctx context.Context, d sessionDelivery, dsh ...bool) error {
	d.UpdatedAt = s.timeNow().UTC()
	// 终态清掉正文，唯独「没送到」留着：网页刷新后要能把没送出去的话连同正文画出来，由用户重发或丢弃
	// （重发同一段话时旧记录的正文随之清掉，见 create；最长保留 sessionDeliveryFailedTextKeep）。
	if !keepsDeliveryText(d, dsh...) {
		d.Text = "" // 对提问的答复留着正文：卡上要回显「你的回答」
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		k := deliveryKey(d.Owner, d.SessionID, d.DeliveryID)
		old, ok := s.deliveries[k]
		if !ok {
			return sql.ErrNoRows
		}
		if !deliveryPending(old) {
			return nil
		}
		if old.InitialReadyAt != nil {
			d.InitialReadyAt = old.InitialReadyAt
		}
		d.startClaimed = old.startClaimed
		d.withdrawStatus, d.withdrawReceipt = old.withdrawStatus, old.withdrawReceipt
		d.MentionText = old.MentionText
		d.AnswerShown = old.AnswerShown
		if d.Text == "" {
			d.AnswerShown = ""
		}
		if (d.State == "failed" || notConfirmedRow(d)) && !keepsFailedText(d) && !keepsUnconfirmedText(d) {
			d.MentionText = ""
		}
		s.deliveries[k] = d
		if deliveryAccepted(d.Outcome) && d.DraftRev != nil {
			dk := deliveryScope(d.Owner, d.SessionID)
			cur, exists := s.drafts[dk]
			if exists && cur.Rev == *d.DraftRev {
				cur.Text = ""
				cur.DeliveryID = ""
				cur.RestoredFrom = ""
				cur.Mentions = nil
				cur.Rev++
				cur.UpdatedAt = d.UpdatedAt
				s.drafts[dk] = cur
			}
		}
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	failures, err := failedAttachmentsColumn(d)
	if err != nil {
		return err
	}
	atts, err := deliveryAttachmentsJSON(d)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE session_deliveries SET failed_attachments=?,staged_attachment_ids=?,staged_attachments_resolved=?,staged_resolved_at=?,attachments=?,state=?,outcome=?,reason=?,generation=?,attempts=?,text=?,answer_shown=IF(?,NULL,answer_shown),mention_text=IF(?,NULL,mention_text),updated_at=?,written_at=?,waiting_since=?,delivery_attempt=?,blocked_by=?,delivery_via=?,delivery_revision=?,initial_ready_at=COALESCE(initial_ready_at,?) WHERE owner=? AND session_id=? AND delivery_id=? AND state IN ('pending','inflight')`, failures, stagedAttachmentIDsColumn(d), d.StagedAttachmentsResolved, writtenAtColumn(d.StagedResolvedAt), atts, d.State, d.Outcome, d.Reason, d.Generation, d.Attempts, d.Text, d.Text == "", (d.State == "failed" || notConfirmedRow(d)) && !keepsFailedText(d) && !keepsUnconfirmedText(d), d.UpdatedAt, writtenAtColumn(d.WrittenAt), writtenAtColumn(d.WaitingSince), d.Attempt, d.BlockedBy, d.Via, d.Revision, writtenAtColumn(d.InitialReadyAt), d.Owner, d.SessionID, d.DeliveryID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 {
		if err := appendDeliveryEventTx(ctx, tx, d); err != nil {
			return err
		}
	}
	if n > 0 && deliveryAccepted(d.Outcome) && d.DraftRev != nil {
		_, err = tx.ExecContext(ctx, `UPDATE session_drafts SET text='',delivery_id='',restored_from='',mentions=NULL,rev=rev+1,updated_at=? WHERE owner=? AND session_id=? AND rev=?`, d.UpdatedAt, d.Owner, d.SessionID, *d.DraftRev)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// refine 在消息已经提交（state=done）之后把异步到的结果写回：已写入 → 已送达 / 已排队 → 已送达，
// 配对超时的 not_confirmed 迟到的配对也走这里补成已送达；DSH 的对话内失败同时收成 failed。
func (s *sessionDeliveryStore) refine(ctx context.Context, d sessionDelivery, dsh ...bool) (bool, error) {
	d.UpdatedAt = s.timeNow().UTC()
	if !keepsDeliveryText(d, dsh...) {
		d.Text = ""
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		k := deliveryKey(d.Owner, d.SessionID, d.DeliveryID)
		old, ok := s.deliveries[k]
		if !ok || old.State != "done" {
			return false, nil
		}
		old.State, old.Outcome, old.Reason, old.Text, old.UpdatedAt, old.Revision = d.State, d.Outcome, d.Reason, d.Text, d.UpdatedAt, d.Revision
		s.deliveries[k] = old
		return true, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, `UPDATE session_deliveries SET state=?,outcome=?,reason=?,text=?,updated_at=?,delivery_revision=? WHERE owner=? AND session_id=? AND delivery_id=? AND state='done'`, d.State, d.Outcome, d.Reason, d.Text, d.UpdatedAt, d.Revision, d.Owner, d.SessionID, d.DeliveryID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if n > 0 {
		if err := appendDeliveryEventTx(ctx, tx, d); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n > 0, nil
}

// deliveryAccepted：消息已经进了智能体的输入（输入框里提交了），网页草稿此时可以清掉。
func deliveryAccepted(outcome string) bool {
	return outcome == wire.DeliverWritten || outcome == wire.DeliverDelivered
}

func (s *sessionDeliveryStore) pendingCount(ctx context.Context, owner, sid string) (int, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		n := 0
		for _, d := range s.deliveries {
			if (owner == "" || d.Owner == owner) && d.SessionID == sid && deliveryPending(d) {
				n++
			}
		}
		return n, nil
	}
	query := `SELECT COUNT(*) FROM session_deliveries WHERE session_id=? AND state IN ('pending','inflight')`
	args := []any{sid}
	if owner != "" {
		query += ` AND owner=?`
		args = append(args, owner)
	}
	var count int
	err := s.db.QueryRowContext(ctx, query, args...).Scan(&count)
	return count, err
}

func (s *sessionDeliveryStore) forgetMemorySession(sid string) {
	if s.db != nil {
		return
	} // MySQL removes these rows in DeleteSession's transaction.
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, d := range s.deliveries {
		if d.SessionID == sid {
			delete(s.deliveries, k)
		}
	}
	for k := range s.drafts {
		if strings.HasSuffix(k, "\x00"+sid) {
			delete(s.drafts, k)
		}
	}
}

// A cursor over the primary key prevents 500 offline deliveries from starving
// newer sessions. One bounded page is retried per worker tick, then it wraps.
func (s *sessionDeliveryStore) pendingPage(ctx context.Context, after string) ([]sessionDelivery, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		rows := []sessionDelivery{}
		for k, d := range s.deliveries {
			if k > after && deliveryPending(d) {
				rows = append(rows, d)
			}
		}
		sort.Slice(rows, func(i, j int) bool {
			return deliveryKey(rows[i].Owner, rows[i].SessionID, rows[i].DeliveryID) < deliveryKey(rows[j].Owner, rows[j].SessionID, rows[j].DeliveryID)
		})
		if len(rows) > 500 {
			rows = rows[:500]
		}
		return rows, nil
	}
	q := `SELECT ` + deliveryColumns + ` FROM session_deliveries WHERE state IN ('pending','inflight')`
	args := []any{}
	if after != "" {
		parts := strings.SplitN(after, "\x00", 3)
		if len(parts) != 3 {
			return nil, errors.New("invalid_cursor")
		}
		q += ` AND (owner,session_id,delivery_id)>(?,?,?)`
		for _, v := range parts {
			args = append(args, v)
		}
	}
	q += ` ORDER BY owner,session_id,delivery_id LIMIT 500`
	records, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer records.Close()
	rows := []sessionDelivery{}
	for records.Next() {
		d, err := scanDelivery(records)
		if err != nil {
			return nil, err
		}
		rows = append(rows, d)
	}
	return rows, records.Err()
}

func (s *sessionDeliveryStore) timeNow() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}
func (s *sessionDeliveryStore) lookup(ctx context.Context, owner, sid, id string) (sessionDelivery, error) {
	if s.db != nil {
		return scanDelivery(s.db.QueryRowContext(ctx, `SELECT `+deliveryColumns+` FROM session_deliveries WHERE owner=? AND session_id=? AND delivery_id=?`, owner, sid, id))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.deliveries[deliveryKey(owner, sid, id)]
	if !ok {
		return d, sql.ErrNoRows
	}
	return d, nil
}

// writtenAtColumn：没有就落 NULL。
func writtenAtColumn(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC()
}

// insertFailedTimeout 为一条从没送出去就过期的暂存消息，用它自己的编号落一行 failed(timeout)，CreatedAt 取受理时刻。
// 幂等：同会话、同发送者、同编号已有一行就什么都不做（返回 false）。会话已被删除时同样不做。
func (s *sessionDeliveryStore) insertFailedTimeout(ctx context.Context, d sessionDelivery) (bool, error) {
	if d.Recipient == "" {
		d.Recipient = d.Owner
	}
	d.TextHash = deliveryHash(d.Text)
	d.TextLength = len(d.Text)
	d.State, d.Outcome, d.Reason = "failed", wire.DeliverFailed, "timeout"
	d.UpdatedAt = s.timeNow().UTC()
	if d.CreatedAt.IsZero() {
		d.CreatedAt = d.UpdatedAt
	}
	d.CreatedAt = d.CreatedAt.UTC()
	if !keepsFailedText(d) {
		d.Text = ""
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		k := deliveryKey(d.Owner, d.SessionID, d.DeliveryID)
		if _, ok := s.deliveries[k]; ok {
			return false, nil
		}
		s.deliveries[k] = d
		return true, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err = lockDeliverySessionCL(ctx, tx, d.SessionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	var exists int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_deliveries WHERE owner=? AND session_id=? AND delivery_id=?`, d.Owner, d.SessionID, d.DeliveryID).Scan(&exists); err != nil {
		return false, err
	}
	if exists > 0 {
		return false, nil
	}
	kind, page, request, session := deliveryOriginColumns(d)
	atts, err := deliveryAttachmentsJSON(d)
	if err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO session_deliveries (`+deliveryColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,NULL,?,?,NULL,NULL,NULL)`, d.Owner, d.Recipient, d.SessionID, d.DeliveryID, d.Source, d.TextHash, d.TextLength, d.Text, d.State, d.Outcome, d.Reason, d.Generation, d.DraftRev, d.Attempts, kind, page, request, session, atts, deliveryMentionColumn(d), d.CreatedAt, d.UpdatedAt, nil, answerShownColumn(d), d.OnQuestion, d.Initial, writtenAtColumn(d.WaitingSince), d.Attempt, d.BlockedBy, d.Via, initialSeqColumn(d), d.Revision, d.InitialLegacy, d.WhenBusy, d.InitialRequestID, d.InitialMachineID, stagedAttachmentIDsColumn(d), d.StagedAttachmentsResolved); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// reviveProvisional：暂定超时（relay 等了 2 分钟没有回执）的行，之后收到 Generation 一致的回执，用真实结果覆盖。
// 返回 (是否改到了, 这行是不是已被用户重发顶替)。被顶替的行只更新结果，仍不展示。
func (s *sessionDeliveryStore) reviveProvisional(ctx context.Context, d sessionDelivery, dsh ...bool) (revived, replaced bool, err error) {
	resolved := d
	resolved.State = "done"
	keepText := keepsDeliveryText(resolved, len(dsh) > 0 && dsh[0])
	now := s.timeNow().UTC()
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		k := deliveryKey(d.Owner, d.SessionID, d.DeliveryID)
		old, ok := s.deliveries[k]
		if !ok || old.Generation == "" || old.Generation != d.Generation {
			return false, false, nil
		}
		switch {
		case old.State == "failed" && old.Reason == deliveryReasonProvisional:
			old.State, old.Outcome, old.Reason, old.MentionText = "done", d.Outcome, d.Reason, ""
			if !keepText {
				old.Text = ""
			}
		case old.State == deliveryStateReplaced && old.Reason == deliveryReasonReplacedPro:
			old.Outcome, old.Reason = d.Outcome, deliveryReasonReplaced
			replaced = true
		default:
			return false, false, nil
		}
		old.WrittenAt, old.UpdatedAt = d.WrittenAt, now
		s.deliveries[k] = old
		return true, replaced, nil
	}
	res, err := s.db.ExecContext(ctx, `UPDATE session_deliveries SET state='done',outcome=?,reason=?,text=IF(?,text,''),mention_text=NULL,written_at=?,updated_at=? WHERE owner=? AND session_id=? AND delivery_id=? AND generation=? AND generation<>'' AND state='failed' AND reason=?`,
		d.Outcome, d.Reason, keepText, writtenAtColumn(d.WrittenAt), now, d.Owner, d.SessionID, d.DeliveryID, d.Generation, deliveryReasonProvisional)
	if err != nil {
		return false, false, err
	}
	if n, e := res.RowsAffected(); e != nil || n > 0 {
		return e == nil, false, e
	}
	res, err = s.db.ExecContext(ctx, `UPDATE session_deliveries SET outcome=?,reason=?,written_at=?,updated_at=? WHERE owner=? AND session_id=? AND delivery_id=? AND generation=? AND generation<>'' AND state=? AND reason=?`,
		d.Outcome, deliveryReasonReplaced, writtenAtColumn(d.WrittenAt), now, d.Owner, d.SessionID, d.DeliveryID, d.Generation, deliveryStateReplaced, deliveryReasonReplacedPro)
	if err != nil {
		return false, false, err
	}
	n, err := res.RowsAffected()
	return n > 0, true, err
}

// replyAttempts 取一个提问的所有答复尝试（reply:<waitId>:<n>），含已被顶替的，不论发送者，按 n 升序。
func (s *sessionDeliveryStore) replyAttempts(ctx context.Context, sid, waitID string) ([]sessionDelivery, error) {
	prefix := wire.ReplyDeliveryPrefix(waitID)
	var out []sessionDelivery
	if s.db == nil {
		s.mu.Lock()
		for _, d := range s.deliveries {
			if d.SessionID == sid && strings.HasPrefix(d.DeliveryID, prefix) {
				out = append(out, d)
			}
		}
		s.mu.Unlock()
	} else {
		rows, err := s.db.QueryContext(ctx, `SELECT `+deliveryColumns+` FROM session_deliveries WHERE session_id=? AND LEFT(delivery_id,?)=?`, sid, utf8.RuneCountInString(prefix), prefix)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			d, err := scanDelivery(rows)
			if err != nil {
				return nil, err
			}
			out = append(out, d)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool {
		_, ni, _ := wire.ParseReplyDeliveryID(out[i].DeliveryID)
		_, nj, _ := wire.ParseReplyDeliveryID(out[j].DeliveryID)
		if ni != nj {
			return ni < nj
		}
		return out[i].Owner < out[j].Owner
	})
	return out, nil
}

// provisionalRows 取会话里暂定超时的行（含已被用户重发顶替的），给迟到的回执找主人。
func (s *sessionDeliveryStore) provisionalRows(ctx context.Context, sid string) ([]sessionDelivery, error) {
	var out []sessionDelivery
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, d := range s.deliveries {
			if d.SessionID == sid && (d.Reason == deliveryReasonProvisional || d.Reason == deliveryReasonReplacedPro) {
				out = append(out, d)
			}
		}
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+deliveryColumns+` FROM session_deliveries WHERE session_id=? AND reason IN (?,?)`, sid, deliveryReasonProvisional, deliveryReasonReplacedPro)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// unconfirmedDeliveries returns only unresolved candidates; the durable turn
// history is checked by the caller before it closes a generation.
func (s *sessionDeliveryStore) unconfirmedDeliveries(ctx context.Context, sid string) ([]sessionDelivery, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		var out []sessionDelivery
		for _, d := range s.deliveries {
			if d.SessionID == sid && notConfirmedRow(d) && d.Generation != "" {
				out = append(out, d)
			}
		}
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+deliveryColumns+` FROM session_deliveries WHERE session_id=? AND state='done' AND outcome='not_confirmed' AND generation<>''`, sid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessionDelivery
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *sessionDeliveryStore) expiredUnconfirmed(ctx context.Context, cutoff time.Time) ([]sessionDelivery, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		var out []sessionDelivery
		for _, d := range s.deliveries {
			base, started := replayBase(d)
			if notConfirmedRow(d) && d.Generation != "" && started && !base.After(cutoff) {
				out = append(out, d)
			}
		}
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+deliveryColumns+` FROM session_deliveries d WHERE state='done' AND outcome='not_confirmed' AND generation<>'' AND (CASE WHEN initial_delivery THEN COALESCE(initial_ready_at,created_at) ELSE created_at END)<=? AND NOT EXISTS (SELECT 1 FROM session_events e WHERE e.session_id=d.session_id AND e.type='turn.done' AND e.generation=d.generation)`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessionDelivery
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *sessionDeliveryStore) writtenDeliveries(ctx context.Context, sid string) ([]sessionDelivery, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		var out []sessionDelivery
		for _, d := range s.deliveries {
			if d.SessionID == sid && d.State == "done" && d.Outcome == wire.DeliverWritten {
				out = append(out, d)
			}
		}
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+deliveryColumns+` FROM session_deliveries WHERE session_id=? AND state='done' AND outcome='written'`, sid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessionDelivery
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *sessionDeliveryStore) pendingInitialStarts(ctx context.Context, machine, request string) ([]sessionDelivery, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		var out []sessionDelivery
		for _, d := range s.deliveries {
			if d.Initial && deliveryPending(d) && (machine == "" || d.InitialMachineID == machine) && (request == "" || d.InitialRequestID == request) {
				out = append(out, d)
			}
		}
		return out, nil
	}
	q := `SELECT ` + deliveryColumns + ` FROM session_deliveries WHERE initial_delivery=TRUE AND state IN ('pending','inflight')`
	args := []any{}
	if machine != "" {
		q += ` AND initial_machine_id=?`
		args = append(args, machine)
	}
	if request != "" {
		q += ` AND initial_request_id=?`
		args = append(args, request)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessionDelivery
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// appendDeliveryEventTx persists the event with the state transition, so a
// relay crash cannot lose a wait_events notification after the row commits.
func appendDeliveryEventTx(ctx context.Context, tx *sql.Tx, d sessionDelivery) error {
	if d.Revision == 0 || d.Origin == nil || d.Origin.Kind != wire.OriginSession || d.Origin.SessionID == "" {
		return nil
	}
	source := fmt.Sprintf("delivery:%s:%d", d.DeliveryID, d.Revision)
	dedupe := deliveryEventDedupe(d.SessionID, source)
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_events WHERE owner=? AND dedupe_key=?`, d.Owner, dedupe).Scan(&exists); err != nil {
		return err
	}
	if exists > 0 {
		return nil
	}
	payload, err := json.Marshal(deliveryEventDetail(d, source))
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if _, err = tx.ExecContext(ctx, `INSERT INTO agent_event_heads (owner,last_cursor,updated_at) VALUES (?,1,?) ON DUPLICATE KEY UPDATE last_cursor=last_cursor+1,updated_at=VALUES(updated_at)`, d.Owner, now); err != nil {
		return err
	}
	var cursor uint64
	if err = tx.QueryRowContext(ctx, `SELECT last_cursor FROM agent_event_heads WHERE owner=?`, d.Owner).Scan(&cursor); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO agent_events (owner,cursor_id,kind,session_id,decision_id,dispatcher_session,dispatcher_credential,asker_credential,dedupe_key,payload_json,created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)`, d.Owner, cursor, "session.delivery", d.SessionID, "", d.Origin.SessionID, "", "", dedupe, payload, now)
	return err
}

func deliveryEventDedupe(sessionID, source string) string {
	sum := sha256.Sum256([]byte(sessionID + "\x00" + source))
	return "delivery-hash:" + hex.EncodeToString(sum[:])
}

// finishWrittenFailure settles a handed-off message when the daemon reports
// that the session ended or its deadline elapsed before it was consumed.
func (s *sessionDeliveryStore) finishWrittenFailure(ctx context.Context, d sessionDelivery) (bool, error) {
	d.UpdatedAt = s.timeNow().UTC()
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		k := deliveryKey(d.Owner, d.SessionID, d.DeliveryID)
		old, ok := s.deliveries[k]
		if !ok || old.State != "done" || old.Outcome != wire.DeliverWritten {
			return false, nil
		}
		old.State = "failed"
		old.Outcome = d.Outcome
		old.Reason = d.Reason
		old.Via = d.Via
		old.Revision = d.Revision
		old.UpdatedAt = d.UpdatedAt
		s.deliveries[k] = old
		return true, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE session_deliveries SET state='failed',outcome=?,reason=?,delivery_via=?,delivery_revision=?,updated_at=? WHERE owner=? AND session_id=? AND delivery_id=? AND state='done' AND outcome='written'`, d.Outcome, d.Reason, d.Via, d.Revision, d.UpdatedAt, d.Owner, d.SessionID, d.DeliveryID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n > 0 {
		if err := appendDeliveryEventTx(ctx, tx, d); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *sessionDeliveryStore) nativeQueued(ctx context.Context, cutoff time.Time) ([]sessionDelivery, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		var out []sessionDelivery
		for _, d := range s.deliveries {
			if d.State == "done" && d.Outcome == wire.DeliverWritten && wire.IsNativeQueuedReason(d.Reason) {
				out = append(out, d)
			}
		}
		return out, nil
	}
	rows, err := nativeQueuedSessionRowsCL(ctx, s.db, `SELECT `+deliveryColumns+` FROM session_deliveries WHERE state='done' AND outcome='written' AND reason IN ('native_queued','send_now_unavailable')`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessionDelivery
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// lostPairCandidates lists written deliveries without a native queue mark
// whose turn ended before cutoff; their pairing receipt can no longer arrive.
func (s *sessionDeliveryStore) lostPairCandidates(ctx context.Context, cutoff time.Time) ([]sessionDelivery, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		var out []sessionDelivery
		for _, d := range s.deliveries {
			if d.State == "done" && d.Outcome == wire.DeliverWritten && d.Reason == "" && d.Generation != "" && d.WrittenAt != nil && !d.WrittenAt.After(cutoff) {
				out = append(out, d)
			}
		}
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+deliveryColumns+` FROM session_deliveries d WHERE state='done' AND outcome='written' AND reason='' AND generation<>'' AND EXISTS (SELECT 1 FROM session_events e WHERE e.session_id=d.session_id AND e.type='turn.done' AND e.generation=d.generation AND e.at<=?) ORDER BY created_at LIMIT 500`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessionDelivery
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *sessionDeliveryStore) initialForSession(ctx context.Context, sid string) (sessionDelivery, error) {
	if s.db != nil {
		return scanDelivery(s.db.QueryRowContext(ctx, `SELECT `+deliveryColumns+` FROM session_deliveries WHERE session_id=? AND initial_delivery=TRUE LIMIT 1`, sid))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.deliveries {
		if d.SessionID == sid && d.Initial {
			return d, nil
		}
	}
	return sessionDelivery{}, sql.ErrNoRows
}

func (s *sessionDeliveryStore) legacyWrittenSessions(ctx context.Context) ([]string, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		var ids []string
		for _, d := range s.deliveries {
			if d.Initial && d.InitialLegacy && d.State == "done" && d.Outcome == wire.DeliverWritten {
				ids = append(ids, d.SessionID)
			}
		}
		return ids, nil
	}
	rows, err := legacyWrittenSessionRowsCL(ctx, s.db, `SELECT session_id FROM session_deliveries WHERE initial_delivery=TRUE AND initial_legacy=TRUE AND state='done' AND outcome='written'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// claimInitialStart fences duplicate launch attempts across relay replicas.
func (s *sessionDeliveryStore) claimInitialStart(ctx context.Context, d sessionDelivery) (bool, error) {
	if s.db != nil {
		result, err := s.db.ExecContext(ctx, `UPDATE session_deliveries SET initial_start_claimed=TRUE WHERE owner=? AND session_id=? AND delivery_id=? AND initial_delivery=TRUE AND state='pending' AND initial_start_claimed=FALSE`, d.Owner, d.SessionID, d.DeliveryID)
		if err != nil {
			return false, err
		}
		n, err := result.RowsAffected()
		return n == 1, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := deliveryKey(d.Owner, d.SessionID, d.DeliveryID)
	old, ok := s.deliveries[key]
	if !ok || !old.Initial || old.State != "pending" || old.startClaimed {
		return false, nil
	}
	old.startClaimed = true
	s.deliveries[key] = old
	return true, nil
}

func (s *sessionDeliveryStore) withdrawResult(ctx context.Context, d sessionDelivery, status, receipt string) (string, string, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		key := deliveryKey(d.Owner, d.SessionID, d.DeliveryID)
		old, ok := s.deliveries[key]
		if !ok {
			return "", "", sql.ErrNoRows
		}
		if old.withdrawStatus == "" && status != "" {
			old.withdrawStatus, old.withdrawReceipt = status, receipt
			s.deliveries[key] = old
		}
		return old.withdrawStatus, old.withdrawReceipt, nil
	}
	if status != "" {
		if _, err := s.db.ExecContext(ctx, `UPDATE session_deliveries SET withdraw_status=?,withdraw_receipt=? WHERE owner=? AND session_id=? AND delivery_id=? AND withdraw_status=''`, status, receipt, d.Owner, d.SessionID, d.DeliveryID); err != nil {
			return "", "", err
		}
	}
	var savedStatus, savedReceipt string
	err := s.db.QueryRowContext(ctx, `SELECT withdraw_status,withdraw_receipt FROM session_deliveries WHERE owner=? AND session_id=? AND delivery_id=?`, d.Owner, d.SessionID, d.DeliveryID).Scan(&savedStatus, &savedReceipt)
	return savedStatus, savedReceipt, err
}

func (a *App) savedWithdrawResult(ctx context.Context, d sessionDelivery, status, receipt string) (any, error) {
	status, receipt, err := a.deliveries.withdrawResult(ctx, d, status, receipt)
	if err != nil {
		return nil, err
	}
	if status == "" {
		return nil, nil
	}
	out := map[string]any{"status": status}
	if status != "withdrawn" {
		out["receipt"] = receipt
	}
	return out, nil
}

// hasGeneration distinguishes a legacy bare prompt from a delivery-owned turn;
// unlike list it must prove absence over the whole session, not a bounded page.
func (s *sessionDeliveryStore) hasGeneration(ctx context.Context, sid, generation string) (bool, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, d := range s.deliveries {
			if d.SessionID == sid && d.Generation == generation {
				return true, nil
			}
		}
		return false, nil
	}
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM session_deliveries WHERE session_id=? AND generation=?)`, sid, generation).Scan(&found)
	return found, err
}

func (s *sessionDeliveryStore) recentNonBlankDraftSessions(ctx context.Context, since time.Time) (map[string]time.Time, error) {
	out := map[string]time.Time{}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		for key, d := range s.drafts {
			if strings.TrimSpace(d.Text) != "" && d.UpdatedAt.After(since) {
				_, sid, _ := strings.Cut(key, "\x00")
				if d.UpdatedAt.After(out[sid]) {
					out[sid] = d.UpdatedAt
				}
			}
		}
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT session_id,updated_at FROM session_drafts WHERE CHAR_LENGTH(TRIM(text))>0 AND updated_at>? LIMIT 5000`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var sid string
		var at time.Time
		if err := rows.Scan(&sid, &at); err != nil {
			return nil, err
		}
		if at.After(out[sid]) {
			out[sid] = at
		}
	}
	return out, rows.Err()
}
