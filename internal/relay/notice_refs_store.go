package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/wire"
)

// notice_refs_store.go —— 通知背后的编号（NT 设计）。
//
// 通知正文不再夹带编号：relay 在通知离开之前，把它的编号记在这里，键是对话条目上能看到的送达编号。
// 对话页按条目上的送达编号查表，补出可点的小标签；智能体经 get_notice_refs 按通知取编号。
// 同一个送达编号重复写只留一份（幂等）。保留期与送达记录里没送到的正文一致，对话被删时连带删除。

// 通知编号记录的来源。decision / decision_forward 只由 relay 的决策送达路径写（真伪即在册）；
// relay_answer 只在转达的答复验证通过时写。
const (
	noticeSourceMember          = "member_notice"
	noticeSourceDecision        = "decision"
	noticeSourceDecisionForward = "decision_forward"
	noticeSourceRelayAnswer     = "relay_answer"
)

func noticeSourceValid(s string) bool {
	switch s {
	case noticeSourceMember, noticeSourceDecision, noticeSourceDecisionForward, noticeSourceRelayAnswer:
		return true
	}
	return false
}

const (
	noticeRefsMaxPerNotice = 64
	noticeRefLabelMax      = 40
	noticeSummaryMax       = 120
)

var (
	errNoticeRefsInvalid = errors.New("notice_refs_invalid")
	errNoticeRefsPage    = errors.New("invalid_arguments")
)

// noticeRefRecord 是 session_notice_refs 的一行。
type noticeRefRecord struct {
	Owner      string
	SessionID  string
	NoticeID   string // 条目上的送达编号原文
	DeliveryID string // 送达表里的原始编号；成员提醒为空
	Source     string
	Summary    string
	Refs       []wire.NoticeRef
	CreatedAt  time.Time
}

func noticeKeyOf(noticeID string) string {
	sum := sha256.Sum256([]byte(noticeID))
	return hex.EncodeToString(sum[:])
}

// validate 是仓储入口的校验：库是 MySQL 8.0.13，不执行 CHECK，kind 的合法性只能在这里守。
func (r noticeRefRecord) validate() error {
	if r.Owner == "" || r.SessionID == "" || r.NoticeID == "" || utf8.RuneCountInString(r.NoticeID) > 1024 || !noticeSourceValid(r.Source) {
		return errNoticeRefsInvalid
	}
	if len(r.Refs) == 0 || len(r.Refs) > noticeRefsMaxPerNotice || utf8.RuneCountInString(r.DeliveryID) > 255 {
		return errNoticeRefsInvalid
	}
	for _, ref := range r.Refs {
		if !wire.NoticeRefKnown(ref.Kind) || ref.ID == "" || utf8.RuneCountInString(ref.ID) > 191 || utf8.RuneCountInString(ref.Label) > noticeRefLabelMax+1 || utf8.RuneCountInString(ref.Parent) > 191 {
			return errNoticeRefsInvalid
		}
	}
	return nil
}

type noticeRefStore struct {
	db  *sql.DB
	now func() time.Time
	mu  sync.Mutex
	// 内存实现（开发 / 单测）：键 session\x00noticeKey。
	rows map[string]noticeRefRecord
	// failPut 供单测注入「写失败」：非空时 put 直接返回它。
	failPut error
}

func newNoticeRefStore(db *sql.DB) *noticeRefStore {
	return &noticeRefStore{db: db, rows: map[string]noticeRefRecord{}}
}

func (s *noticeRefStore) timeNow() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func memNoticeKey(sid, noticeID string) string { return sid + "\x00" + noticeKeyOf(noticeID) }

// put 幂等写入：同一个送达编号再写一次，refs / 摘要换成这一份，行数不变，创建时间沿用第一次。
func (s *noticeRefStore) put(ctx context.Context, r noticeRefRecord) error {
	if s == nil {
		return errNoticeRefsInvalid
	}
	if s.failPut != nil {
		return s.failPut
	}
	if err := r.validate(); err != nil {
		return err
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = s.timeNow()
	}
	r.CreatedAt = r.CreatedAt.UTC().Truncate(time.Millisecond)
	r.Summary = textx.TruncRunes(r.Summary, noticeSummaryMax)
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		k := memNoticeKey(r.SessionID, r.NoticeID)
		if old, ok := s.rows[k]; ok {
			r.CreatedAt = old.CreatedAt
		}
		r.Refs = append([]wire.NoticeRef(nil), r.Refs...)
		s.rows[k] = r
		return nil
	}
	raw, err := json.Marshal(r.Refs)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO session_notice_refs(owner,session_id,notice_key,notice_id,delivery_id,source,summary,refs_json,created_at) VALUES(?,?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE refs_json=VALUES(refs_json),summary=VALUES(summary)`,
		r.Owner, r.SessionID, noticeKeyOf(r.NoticeID), r.NoticeID, r.DeliveryID, r.Source, r.Summary, string(raw), r.CreatedAt)
	return err
}

func scanNoticeRef(sc interface{ Scan(...any) error }) (noticeRefRecord, error) {
	var r noticeRefRecord
	var raw []byte
	if err := sc.Scan(&r.Owner, &r.SessionID, &r.NoticeID, &r.DeliveryID, &r.Source, &r.Summary, &raw, &r.CreatedAt); err != nil {
		return noticeRefRecord{}, err
	}
	if err := json.Unmarshal(raw, &r.Refs); err != nil {
		return noticeRefRecord{}, err
	}
	r.CreatedAt = r.CreatedAt.UTC()
	return r, nil
}

const noticeRefColumns = `owner,session_id,notice_id,delivery_id,source,summary,refs_json,created_at`

// forSession 回这个对话里全部通知编号记录，键是送达编号原文。对话帧补编号时用；查不到就是空。
func (s *noticeRefStore) forSession(ctx context.Context, sid string) (map[string]noticeRefRecord, error) {
	out := map[string]noticeRefRecord{}
	if s == nil {
		return out, nil
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, r := range s.rows {
			if r.SessionID == sid {
				out[r.NoticeID] = r
			}
		}
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+noticeRefColumns+` FROM session_notice_refs WHERE session_id=?`, sid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		r, err := scanNoticeRef(rows)
		if err != nil {
			return nil, err
		}
		out[r.NoticeID] = r
	}
	return out, rows.Err()
}

// get 取一条；owner 和对话都要对得上，别人的编号一律当作没有。
func (s *noticeRefStore) get(ctx context.Context, owner, sid, noticeID string) (noticeRefRecord, bool, error) {
	if s == nil || noticeID == "" {
		return noticeRefRecord{}, false, nil
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		r, ok := s.rows[memNoticeKey(sid, noticeID)]
		if !ok || r.Owner != owner {
			return noticeRefRecord{}, false, nil
		}
		return r, true, nil
	}
	r, err := scanNoticeRef(s.db.QueryRowContext(ctx, `SELECT `+noticeRefColumns+` FROM session_notice_refs WHERE owner=? AND session_id=? AND notice_key=?`, owner, sid, noticeKeyOf(noticeID)))
	if errors.Is(err, sql.ErrNoRows) {
		return noticeRefRecord{}, false, nil
	}
	if err != nil {
		return noticeRefRecord{}, false, err
	}
	return r, true, nil
}

// noticePageToken 是翻页游标：上一页最后一条的（创建时间毫秒, 键）。对智能体是不透明字符串。
func noticePageToken(r noticeRefRecord) string {
	return strconv.FormatInt(r.CreatedAt.UnixMilli(), 10) + ":" + noticeKeyOf(r.NoticeID)
}

func parseNoticePageToken(tok string) (time.Time, string, error) {
	ms, key, ok := strings.Cut(tok, ":")
	if !ok || len(key) != 64 {
		return time.Time{}, "", errNoticeRefsPage
	}
	n, err := strconv.ParseInt(ms, 10, 64)
	if err != nil || n < 0 {
		return time.Time{}, "", errNoticeRefsPage
	}
	return time.UnixMilli(n).UTC(), key, nil
}

// recent 回这个对话最近的通知，最新的在最前。多取一条用来判断后面还有没有更早的。
func (s *noticeRefStore) recent(ctx context.Context, owner, sid string, limit int, before string) (page []noticeRefRecord, more bool, err error) {
	if s == nil || limit <= 0 {
		return nil, false, nil
	}
	var beforeAt time.Time
	var beforeKey string
	if before != "" {
		if beforeAt, beforeKey, err = parseNoticePageToken(before); err != nil {
			return nil, false, err
		}
	}
	var all []noticeRefRecord
	if s.db == nil {
		s.mu.Lock()
		for _, r := range s.rows {
			if r.Owner == owner && r.SessionID == sid {
				all = append(all, r)
			}
		}
		s.mu.Unlock()
		sort.Slice(all, func(i, j int) bool { return noticeNewer(all[i], all[j]) })
		if before != "" {
			kept := all[:0]
			for _, r := range all {
				if r.CreatedAt.Before(beforeAt) || r.CreatedAt.Equal(beforeAt) && noticeKeyOf(r.NoticeID) < beforeKey {
					kept = append(kept, r)
				}
			}
			all = kept
		}
		if len(all) > limit+1 {
			all = all[:limit+1]
		}
	} else {
		q := `SELECT ` + noticeRefColumns + ` FROM session_notice_refs WHERE owner=? AND session_id=?`
		args := []any{owner, sid}
		if before != "" {
			q += ` AND (created_at<? OR (created_at=? AND notice_key<?))`
			args = append(args, beforeAt, beforeAt, beforeKey)
		}
		q += ` ORDER BY created_at DESC, notice_key DESC LIMIT ?`
		args = append(args, limit+1)
		rows, qerr := s.db.QueryContext(ctx, q, args...)
		if qerr != nil {
			return nil, false, qerr
		}
		defer rows.Close()
		for rows.Next() {
			r, serr := scanNoticeRef(rows)
			if serr != nil {
				return nil, false, serr
			}
			all = append(all, r)
		}
		if err = rows.Err(); err != nil {
			return nil, false, err
		}
	}
	if len(all) > limit {
		return all[:limit], true, nil
	}
	return all, false, nil
}

// noticeNewer：创建时间晚的在前，同一毫秒按键倒序（与 SQL 的 ORDER BY 同一口径）。
func noticeNewer(a, b noticeRefRecord) bool {
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.After(b.CreatedAt)
	}
	return noticeKeyOf(a.NoticeID) > noticeKeyOf(b.NoticeID)
}

// purgeBefore 清掉创建时间早于 cutoff 的记录，一次最多 limit 条。
func (s *noticeRefStore) purgeBefore(ctx context.Context, cutoff time.Time, limit int) (int, error) {
	if s == nil {
		return 0, nil
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		n := 0
		for k, r := range s.rows {
			if n >= limit {
				break
			}
			if r.CreatedAt.Before(cutoff) {
				delete(s.rows, k)
				n++
			}
		}
		return n, nil
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM session_notice_refs WHERE created_at<? LIMIT ?`, cutoff.UTC(), limit)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// hasExpired 给清扫任务的就绪探针用：有没有到期可清的。
func (s *noticeRefStore) hasExpired(ctx context.Context, cutoff time.Time) (bool, error) {
	if s == nil {
		return false, nil
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, r := range s.rows {
			if r.CreatedAt.Before(cutoff) {
				return true, nil
			}
		}
		return false, nil
	}
	return saExists(ctx, s.db, `SELECT 1 FROM session_notice_refs WHERE created_at<? LIMIT 1`, cutoff.UTC())
}

// forgetMemorySession 对话被删时连带删除（内存实现）；MySQL 在 DeleteSession 的事务里一并删。
func (s *noticeRefStore) forgetMemorySession(sid string) {
	if s == nil || s.db != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, r := range s.rows {
		if r.SessionID == sid {
			delete(s.rows, k)
		}
	}
}

// noticeSummaryOf 取通知正文里第一行有实质内容的那句（去掉【…】来源标注），工具回包里拿来对照。
func noticeSummaryOf(body string) string {
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		// 开头连续剥掉中文与英文两种来源标注：【云鸢 …】与 [Kite …]。
		for {
			cut, stripped := "", false
			if strings.HasPrefix(line, "【") {
				if end := strings.Index(line, "】"); end >= 0 {
					cut, stripped = line[end+len("】"):], true
				}
			} else if strings.HasPrefix(line, "[Kite") {
				if end := strings.Index(line, "]"); end >= 0 {
					cut, stripped = line[end+1:], true
				}
			}
			if !stripped {
				break
			}
			line = strings.TrimSpace(cut)
		}
		line = strings.TrimPrefix(line, "- ")
		if line == "" {
			continue
		}
		return textx.TruncRunes(line, noticeSummaryMax)
	}
	return ""
}
