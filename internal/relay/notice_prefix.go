package relay

import (
	"regexp"
	"strings"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/wire"
)

// autoNoticePrefix 是云鸢自己送给智能体的自动提醒的统一开头（目录键 notice.prefix.auto，设计）：
// 成员动静摘要、行动摘要提醒、上下文压力提醒都从这里取，Skill 里对智能体说明的也是这一句。
// 对话页认「云鸢提醒」按送达来源，不按这一句——这句话是给智能体看的，改措辞不影响界面。
func autoNoticePrefix(loc agenttext.Locale) string {
	return agenttext.T(loc, "notice.prefix.auto", nil)
}

// withAutoNoticePrefix 给一段提醒加上收件对话语言的统一开头；已经带着的不重复加
// （摘要提醒是在成员动静文本外面再包一层，两种语言的现成开头都认）。
func withAutoNoticePrefix(loc agenttext.Locale, text string) string {
	if strings.HasPrefix(text, autoNoticePrefix(agenttext.ZH)) || strings.HasPrefix(text, autoNoticePrefix(agenttext.EN)) {
		return text
	}
	return autoNoticePrefix(loc) + "\n" + text
}

// noticeText 是一条通知：给智能体和用户看的正文，加上它背后的编号。
// 正文只写结论，不夹编号、工具名和「可核验」一类的话；编号放在 Refs 里，发出之前先落库（notice_refs_store.go），
// 对话页按它画小标签，智能体经 get_notice_refs 取。
// 所有通知类模板都返回这个类型，三个发送入口也只收它：新加一条通知要编译通过，就得给出 Refs。
type noticeText struct {
	Body string
	Refs []wire.NoticeRef
}

// noticeNames 是模板里要把编号换成人话时用的查询；零值什么都查不到（label 留空，不拿编号顶替）。
type noticeNames struct {
	// laneTitle：会话里某一路（laneKey）的标题。
	laneTitle func(owner, taskID, laneKey string) string
	// taskOfSession：成员对话属于哪个会话（tk_…）。
	taskOfSession func(sid string) string
	// sessionTitle：对话的可读标题。
	sessionTitle func(sid string) string
}

func (n noticeNames) lane(owner, taskID, laneKey string) string {
	if n.laneTitle == nil || laneKey == "" {
		return ""
	}
	return n.laneTitle(owner, taskID, laneKey)
}

func (n noticeNames) taskOf(sid string) string {
	if n.taskOfSession == nil || sid == "" {
		return ""
	}
	return n.taskOfSession(sid)
}

func (n noticeNames) titleOf(sid string) string {
	if n.sessionTitle == nil || sid == "" {
		return ""
	}
	return n.sessionTitle(sid)
}

// noticeLabel 把名字收成小标签能放下的样子：去空白和控制字符、脱敏、截断。名字本身像编号时一律留空——
// label 不拿编号顶替（NT 设计 I6）。
func noticeLabel(raw string) string {
	label := textx.SanitizeForNotify(raw, noticeRefLabelMax)
	if label == "" || noticeIDLike.MatchString(label) {
		return ""
	}
	return label
}

// noticeIDLike 认「长得像编号」的字符串：前缀 + 下划线 + 十六进制。
var noticeIDLike = regexp.MustCompile(`\b(?:cc|in|s|tk|sb|c|dc|ap|aq|ak|sr|wp|rq|xd|ds|at|az|ux|mn|vw)_[0-9a-f]{6,}`)

// mergeNoticeRefs 合并几组编号，按（种类, 编号）去重，保持先后顺序。
func mergeNoticeRefs(groups ...[]wire.NoticeRef) []wire.NoticeRef {
	var out []wire.NoticeRef
	seen := map[string]bool{}
	for _, g := range groups {
		for _, r := range g {
			k := r.Kind + "\x00" + r.ID
			if r.ID == "" || seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, r)
		}
	}
	return out
}

// join 把两条通知并成一条：正文之间只隔一个换行（codex 遇到空行会把整条丢掉），编号合并。
func (n noticeText) join(other noticeText) noticeText {
	switch {
	case n.Body == "":
		return other
	case other.Body == "":
		return n
	}
	return noticeText{Body: n.Body + "\n" + other.Body, Refs: mergeNoticeRefs(n.Refs, other.Refs)}
}
