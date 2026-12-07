package convproj

import (
	"strings"
	"unicode/utf8"

	"github.com/lumenlanai/kite/wire"
)

const (
	NavHeadRunes        = 120
	NavTextCap          = 20000
	NavPromptCap        = 2000
	NavIndexBudgetBytes = 512 << 10
	NavIndexMaxEntries  = 4000
)

func NavWeight(it *wire.ConvItem) int64 {
	switch it.Kind {
	case wire.ConvKindUser:
		return int64(80 + min(utf8.RuneCountInString(it.Text), NavTextCap) + 120*len(it.Attachments))
	case wire.ConvKindText:
		return int64(40 + min(utf8.RuneCountInString(it.Text), NavTextCap))
	case wire.ConvKindWaiting:
		return int64(200 + min(utf8.RuneCountInString(it.Prompt), NavPromptCap))
	default:
		return 40
	}
}

func NavHead(text string) (string, bool) {
	text = strings.Map(func(r rune) rune {
		if r < 32 && r != '\n' {
			return -1
		}
		return r
	}, text)
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		runes := []rune(line)
		if len(runes) > NavHeadRunes {
			return string(runes[:NavHeadRunes]), true
		}
		return line, false
	}
	return "", false
}

func navAll(order []*wire.ConvItem) wire.ConvIndex {
	out := wire.ConvIndex{Entries: []wire.ConvIndexEntry{}}
	for _, it := range order {
		if it.Kind == wire.ConvKindUser && ((it.Sender != nil && it.Sender.Kind == wire.ConvSenderUser) || (it.Sender == nil && it.Source == wire.ConvSourceTerminal)) {
			head, cut := NavHead(it.Text)
			e := wire.ConvIndexEntry{Seq: it.Seq, ID: it.ID, At: it.At, Off: out.Total, Head: head, Cut: cut, Atts: len(it.Attachments)}
			if len(it.Attachments) > 0 {
				e.Att = it.Attachments[0].Name
			}
			out.Entries = append(out.Entries, e)
		}
		out.Total += NavWeight(it)
	}
	return out
}

func navPage(all wire.ConvIndex, since int64) wire.ConvIndex {
	out := wire.ConvIndex{Entries: []wire.ConvIndexEntry{}, Total: all.Total, Since: since}
	bytes := 0
	for _, e := range all.Entries {
		if e.Seq <= since {
			continue
		}
		w := len(e.Head) + len(e.Att) + len(e.ID) + 48
		if len(out.Entries) >= NavIndexMaxEntries || (len(out.Entries) > 0 && bytes+w > NavIndexBudgetBytes) {
			out.More = true
			break
		}
		out.Entries = append(out.Entries, e)
		bytes += w
	}
	return out
}

func BuildNavIndex(order []*wire.ConvItem, sinceSeq int64) wire.ConvIndex {
	return navPage(navAll(order), sinceSeq)
}
