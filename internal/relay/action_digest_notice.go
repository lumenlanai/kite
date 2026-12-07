package relay

import (
	"context"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// Original event text and receipt identity are never trimmed for a summary.
// The summary uses only the remaining wake budget; old daemons keep full Text.
// 摘要那一行只写「【代号】目标。进度」；摘要游标和会话编号放进返回的 Refs，不写进正文。
func (a *App) actionDigestNotice(ctx context.Context, owner, recipient string, text noticeText, entries []wire.MemberNoticeEntry) (noticeText, []wire.MemberNoticeEntry) {
	loc := a.agentLocaleOf(recipient)
	original := text.Body
	out := noticeText{Body: withAutoNoticePrefix(loc, original), Refs: text.Refs}
	for i := range entries {
		entries[i].Text = withAutoNoticePrefix(loc, entries[i].Text)
	}
	c := agentCredential{ID: "session:" + recipient, Owner: owner, Scopes: agentScopes}
	d, belongs, err := a.wakeActionDigest(ctx, c)
	if !belongs || err != nil {
		return out, entries
	}
	first, _, _ := strings.Cut(d.Text, "\n")
	appended := false
	summary := func(original string) string {
		budget := actionDigestWakeBytes - len(original) - 1
		if budget <= 0 {
			return original
		}
		line := clampUTF8(first, budget)
		if line == "" {
			return original
		}
		appended = true
		return original + "\n" + line
	}
	out.Body = summary(out.Body)
	if len(entries) > 0 {
		entries[0].Text = summary(entries[0].Text)
	}
	if appended {
		extra := []wire.NoticeRef{}
		if d.Cursor != "" {
			extra = append(extra, wire.NoticeRef{Kind: wire.NoticeRefDigestCursor, ID: d.Cursor})
		}
		if s, ok := a.sessions.Get(recipient); ok && s.TaskID != "" {
			label := ""
			if t, ok := a.taskOf(s.TaskID); ok {
				label = noticeLabel(t.Codename)
			}
			extra = append(extra, wire.NoticeRef{Kind: wire.NoticeRefAction, ID: s.TaskID, Label: label})
		}
		out.Refs = mergeNoticeRefs(out.Refs, extra)
	}
	return out, entries
}
