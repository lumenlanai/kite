// Package termmark reads shell-integration marks from a PTY byte stream.
package termmark

import (
	"bytes"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/redact"
)

const (
	maxMarkerBytes = 64 * 1024
	pushInterval   = time.Second
)

type scanState uint8

const (
	ground scanState = iota
	escape
	osc
	oscEscape
)

// Command is a redacted command observed through shell integration.
type Command struct {
	Text     string
	Running  bool
	ExitCode *int
	At       int64
}

// Tracker owns one PTY's parser and coalesces changes until the next push.
// The output loop calls its methods serially. Published commands are immutable.
type Tracker struct {
	state    scanState
	body     []byte
	overflow bool
	pending  string
	command  *Command
	sent     *Command
	nextPush time.Time
}

// Feed accepts PTY output, including markers split across arbitrary reads.
func (t *Tracker) Feed(data []byte, now time.Time) {
	for len(data) > 0 {
		if t.state == ground {
			i := bytes.IndexByte(data, '\x1b')
			if i < 0 {
				return
			}
			data = data[i+1:]
			t.state = escape
			continue
		}
		b := data[0]
		data = data[1:]
		switch t.state {
		case escape:
			t.startEscape(b)
		case osc:
			switch b {
			case '\a':
				t.finish(now)
			case '\x1b':
				t.state = oscEscape
			case '\x18', '\x1a': // CAN / SUB abort the OSC.
				t.body, t.state = nil, ground
			default:
				if len(t.body) < maxMarkerBytes {
					t.body = append(t.body, b)
				} else {
					t.overflow = true
				}
			}
		case oscEscape:
			if b == '\\' {
				t.finish(now)
			} else {
				// An ESC that doesn't form ST cancels the old OSC and starts a new escape.
				t.startEscape(b)
			}
		}
	}
}

func (t *Tracker) startEscape(b byte) {
	t.body, t.overflow = nil, false
	switch b {
	case ']':
		t.state = osc
	case '\x1b':
		t.state = escape
	default:
		t.state = ground
	}
}

func (t *Tracker) finish(now time.Time) {
	body, overflow := t.body, t.overflow
	t.body, t.overflow, t.state = nil, false, ground
	if overflow {
		// A truncated command cannot be safely decoded or redacted.
		if bytes.HasPrefix(body, []byte("633;E;")) {
			t.pending = ""
		}
		return
	}
	protocol, marker, _ := strings.Cut(string(body), ";")
	if protocol != "133" && protocol != "633" {
		return
	}
	kind, args, _ := strings.Cut(marker, ";")
	switch kind {
	case "A":
		t.pending = ""
		if t.command == nil {
			t.command = &Command{}
		}
	case "E":
		if protocol == "633" {
			text, _, _ := strings.Cut(args, ";") // The optional suffix is a shell nonce.
			t.pending = SafeText(decodeCommand(text))
		}
	case "C":
		if t.pending != "" {
			t.setCommand(t.pending, true, nil, now)
		}
		t.pending = ""
	case "D":
		t.pending = ""
		if t.command != nil && t.command.Running {
			var code *int
			value, _, _ := strings.Cut(args, ";")
			if exit, err := strconv.Atoi(value); err == nil {
				code = &exit
			}
			t.setCommand(t.command.Text, false, code, now)
		}
	}
}

func (t *Tracker) setCommand(text string, running bool, code *int, now time.Time) {
	at := now.UnixMilli()
	if t.command != nil {
		at = max(at, t.command.At+1)
	}
	t.command = &Command{Text: text, Running: running, ExitCode: code, At: at}
}

// Take returns the newest pending change once the push interval allows it.
func (t *Tracker) Take(now time.Time) *Command {
	if t.command == t.sent || now.Before(t.nextPush) {
		return nil
	}
	t.sent = t.command
	t.nextPush = now.Add(pushInterval)
	return t.sent
}

// Pending reports the delay until a withheld change can be sent.
func (t *Tracker) Pending(now time.Time) (time.Duration, bool) {
	return max(0, t.nextPush.Sub(now)), t.command != t.sent
}

func decodeCommand(text string) string {
	if !strings.Contains(text, "\\") {
		return text
	}
	var decoded strings.Builder
	decoded.Grow(len(text))
	for i := 0; i < len(text); i++ {
		if text[i] == '\\' && i+1 < len(text) {
			switch text[i+1] {
			case '\\':
				i++
			case 'x':
				if i+3 < len(text) {
					if value, err := strconv.ParseUint(text[i+2:i+4], 16, 8); err == nil {
						decoded.WriteByte(byte(value))
						i += 3
						continue
					}
				}
			}
		}
		decoded.WriteByte(text[i])
	}
	return decoded.String()
}

// The general redactor recognizes bearer tokens of at least 16 bytes. An
// explicit Authorization header also identifies shorter values.
var authorizationBearer = regexp.MustCompile(`(?i)(\bauthorization:\s*bearer\s+)[a-z0-9._~+/=-]+`)

// SafeText redacts the full command before truncating it to 200 characters.
func SafeText(text string) string {
	text = authorizationBearer.ReplaceAllString(redact.String(text), "${1}[REDACTED:bearer]")
	runes := []rune(text)
	return string(runes[:min(len(runes), 200)])
}

// StripCommandLines removes OSC 633;E metadata from terminal history. Other
// escape sequences (including the ones that render the screen) are preserved.
func StripCommandLines(data []byte) ([]byte, bool) {
	const prefix = "\x1b]633;E;"
	var clean []byte
	for {
		start := bytes.Index(data, []byte(prefix))
		if start < 0 {
			if clean == nil {
				return data, false
			}
			return append(clean, data...), true
		}
		if clean == nil {
			clean = make([]byte, 0, len(data))
		}
		clean = append(clean, data[:start]...)
		data = data[start+len(prefix):]
		end := bytes.IndexAny(data, "\a\x1b\x18\x1a")
		if end < 0 {
			return clean, true
		}
		switch {
		case data[end] != '\x1b':
			end++
		case end+1 < len(data) && data[end+1] == '\\':
			end += 2
		}
		data = data[end:]
	}
}
