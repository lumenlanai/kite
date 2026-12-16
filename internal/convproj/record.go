package convproj

import (
	"strings"
	"unicode/utf8"

	"github.com/lumenlanai/kite/wire"
)

// RecordOptions 是定格一份会话记录时由调用方补上的会话级事实。投影本身只知道对话内容，
// 起止时间、机器、结局这些在会话 / 归档那边。
type RecordOptions struct {
	TaskID       string
	MachineID    string
	MachineName  string
	Vendor       string
	AgentVersion string
	Workspace    string
	StartedAt    int64
	EndedAt      int64
	Outcome      wire.ConvRecordOutcome
	// Complete is supplied by the native reader and records known gaps in its input.
	Complete bool
	Source   string
}

// Record 把当前投影定格成一份会话记录：先把还开着的轮、动作、等待收成终态，
// 再按 seq 升序拷贝条目。只读，不改投影的后续行为。
//
// 记录里不放的东西：进行中层（Live / provisional）、编辑差异原文（在 st.patches 里，记录不带）、
// 提问卡上只在活卡上有意义的 Drive / Phase 与 Reply.Cancellable。
func (p *Projection) Record(opt RecordOptions) wire.ConvRecord {
	if opt.EndedAt == 0 {
		opt.EndedAt = nowMS()
	}
	// 收尾：开着的轮记 ended，还在跑的动作记 unknown，开着的等待撤回。与进程退出同一入口。
	p.ProcessExited(opt.EndedAt)
	return p.RecordNoFinalize(opt)
}

// RecordNoFinalize 同 Record，但收尾已由调用方做过（ACP 会话走 DSHProcessExited，不用 PTY 那套收尾）。
func (p *Projection) RecordNoFinalize(opt RecordOptions) wire.ConvRecord {
	if opt.EndedAt == 0 {
		opt.EndedAt = nowMS()
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	vendor := opt.Vendor
	if vendor == "" {
		vendor = p.opt.Vendor
	}
	source := opt.Source
	if source == "" {
		source = wire.ConvRecordSourceNative
	}
	rec := wire.ConvRecord{
		Schema:       wire.ConvRecordSchema,
		Version:      wire.ConvRecordVersion,
		SessionID:    p.opt.SessionID,
		TaskID:       opt.TaskID,
		MachineID:    opt.MachineID,
		MachineName:  opt.MachineName,
		Vendor:       vendor,
		AgentVersion: opt.AgentVersion,
		Workspace:    opt.Workspace,
		StartedAt:    opt.StartedAt,
		EndedAt:      opt.EndedAt,
		Outcome:      opt.Outcome,
		Source:       source,
		Complete:     opt.Complete,
		LastSeq:      p.st.lastSeq,
		Items:        make([]wire.ConvItem, 0, len(p.st.order)),
	}
	if rec.AgentVersion == "" {
		rec.AgentVersion = p.opt.Version
	}
	for _, it := range p.st.order {
		rec.Items = append(rec.Items, recordItem(*it))
	}
	rec.Counts = recordCounts(rec.Items)
	return rec
}

// recordItem 拷一份条目并去掉只有活卡才有意义的字段。
func recordItem(it wire.ConvItem) wire.ConvItem {
	out := it
	out.Provisional = false
	out.AwaitingApproval = false
	if out.Kind == wire.ConvKindWaiting {
		out.Drive = nil
		out.Phase = ""
		if out.Reply != nil {
			reply := *out.Reply
			reply.Cancellable = false
			out.Reply = &reply
		}
	}
	return out
}

// recordCounts 数条目（按种类）与文本字节数。
func recordCounts(items []wire.ConvItem) wire.ConvRecordCounts {
	var c wire.ConvRecordCounts
	for _, it := range items {
		switch it.Kind {
		case wire.ConvKindUser, wire.ConvKindText:
			c.Messages++
		case wire.ConvKindAction:
			c.Actions++
		case wire.ConvKindWaiting:
			if it.WaitKind == wire.ConvWaitQuestion {
				c.Questions++
			}
		}
		c.TextBytes += recordTextBytes(it)
	}
	return c
}

// recordTextBytes 是这一条里会进检索正文与界面正文的文本字节数（不含思考、工具输出）。
func recordTextBytes(it wire.ConvItem) int {
	n := len(it.Text) + len(it.Prompt) + len(it.Answer) + len(it.Detail)
	for _, q := range it.Questions {
		n += len(q.Text)
		if q.Answer != nil {
			n += len(q.Answer.Text)
		}
	}
	return n
}

// RecordMetaOf 取一份记录的元信息（下发网页 / MCP 的那一份，没有正文）。
func RecordMetaOf(rec wire.ConvRecord) wire.ConvRecordMeta {
	return wire.ConvRecordMeta{
		Version:   rec.Version,
		Source:    rec.Source,
		Complete:  rec.Complete,
		StartedAt: rec.StartedAt,
		EndedAt:   rec.EndedAt,
		Outcome:   rec.Outcome,
		Counts:    rec.Counts,
	}
}

// RecordText 是记录派生出的检索正文：按 seq 拼接用户说的、智能体回的、提问题干与所选答案；
// 不含思考、工具输出、命令原文。每份截到 256 KB（超出时保留开头 128 KB 与结尾 128 KB），调用方再按 16 KB 切块。
const (
	recordTextMaxBytes = 256 << 10
	recordTextKeepHead = 128 << 10
	recordTextKeepTail = 128 << 10
)

func RecordText(rec wire.ConvRecord) string {
	var b strings.Builder
	for _, it := range rec.Items {
		switch it.Kind {
		case wire.ConvKindUser, wire.ConvKindText:
			if it.Kind == wire.ConvKindText && it.Result != nil {
				continue // Standalone legacy tool output is readable, not search prose.
			}
			if t := PlainText(it); t != "" {
				b.WriteString(t)
				b.WriteString("\n")
			}
		case wire.ConvKindWaiting:
			if it.WaitKind != wire.ConvWaitQuestion {
				continue
			}
			for _, q := range it.Questions {
				if q.Text != "" {
					b.WriteString(q.Text)
					b.WriteString("\n")
				}
				if q.Answer != nil && q.Answer.Text != "" {
					b.WriteString(q.Answer.Text)
					b.WriteString("\n")
				}
			}
		}
	}
	s := b.String()
	if len(s) <= recordTextMaxBytes {
		return s
	}
	// 截断时保留头尾：开头往往说明这件事是什么，结尾往往是结论。
	return truncateRunes(s[:recordTextKeepHead], true) + "\n…\n" + truncateRunes(s[len(s)-recordTextKeepTail:], false)
}

// truncateRunes 把可能切在多字节字符中间的片段退到字符边界。
func truncateRunes(s string, head bool) string {
	if head {
		for len(s) > 0 {
			r, n := utf8.DecodeLastRuneInString(s)
			if r != utf8.RuneError || n != 1 {
				break
			}
			s = s[:len(s)-1]
		}
		return s
	}
	for len(s) > 0 && !utf8Start(s[0]) {
		s = s[1:]
	}
	return s
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }
