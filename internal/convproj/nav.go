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

type navCached struct {
	weight int64
	entry  bool
	head   string
	cut    bool
	atts   int
	att    string
}

func navIsEntry(it *wire.ConvItem) bool {
	return it.Kind == wire.ConvKindUser && ((it.Sender != nil && it.Sender.Kind == wire.ConvSenderUser) || (it.Sender == nil && it.Source == wire.ConvSourceTerminal))
}

func cacheNav(it *wire.ConvItem) navCached {
	c := navCached{weight: NavWeight(it), entry: navIsEntry(it)}
	if c.entry {
		c.head, c.cut = NavHead(it.Text)
		c.atts = len(it.Attachments)
		if c.atts > 0 {
			c.att = it.Attachments[0].Name
		}
	}
	return c
}

func appendNavItem(out *wire.ConvIndex, it *wire.ConvItem, c navCached) {
	if c.entry {
		out.Entries = append(out.Entries, wire.ConvIndexEntry{
			Seq: it.Seq, ID: it.ID, At: it.At, Off: out.Total, Head: c.head, Cut: c.cut, Atts: c.atts, Att: c.att,
		})
	}
	out.Total += c.weight
}

func navAllCached(order []*wire.ConvItem, nav map[string]navCached) wire.ConvIndex {
	out := wire.ConvIndex{Entries: []wire.ConvIndexEntry{}}
	for _, it := range order {
		c, ok := nav[it.ID]
		if !ok {
			c = cacheNav(it)
			nav[it.ID] = c
		}
		appendNavItem(&out, it, c)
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
	// External callers may supply items without unique IDs. Compute metadata per item.
	out := wire.ConvIndex{Entries: []wire.ConvIndexEntry{}}
	for _, it := range order {
		appendNavItem(&out, it, cacheNav(it))
	}
	return navPage(out, sinceSeq)
}
