package daemon

import (
	"bytes"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// The queue is immediately above the current, bordered Claude input. A printed
// shortcut in transcript output cannot establish that this queue is actionable.
func claudeQueueState(raw []byte, want, verified string) (queued, sendNow bool) {
	entries, sendNow, ok := claudeQueueRegion(raw)
	if !ok {
		return false, false
	}
	for _, text := range entries {
		if text == want || verified != "" && text == verified {
			return true, sendNow
		}
	}
	return false, sendNow
}

func claudeQueueRegion(raw []byte) (entries []string, sendNow, ok bool) {
	// Snapshot painting begins with CAN to cancel a partial escape sequence.
	// It is framing, not part of the first visible queue row.
	lines := splitVisibleLines(bytes.TrimPrefix(raw, []byte{0x18}))
	input := -1
	for i := len(lines) - 1; i > 0; i-- {
		if strings.HasPrefix(strings.TrimSpace(lines[i].text), "❯") && isHorizontalRule(lines[i-1].text) && ruleBelow(lines, i) {
			input = i
			break
		}
	}
	if input < 0 {
		return nil, false, false
	}
	end := input - 1
	for end > 0 && strings.TrimSpace(lines[end-1].text) == "" {
		end--
	}
	hint := -1
	if end > 0 && strings.Join(strings.Fields(strings.ToLower(nativeKeyHintText(lines[end-1].text))), " ") == "ctrl+x ctrl+s to send now" {
		hint = end - 1
		sendNow = true
		end--
	}
	queuePrompt := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[input].text), "❯")) == "Press up to edit queued messages"
	if !sendNow && !queuePrompt {
		return nil, false, false
	}
	start := 0
	for i := end - 1; i >= 0; i-- {
		if strings.HasPrefix(strings.TrimSpace(lines[i].text), "●") || isHorizontalRule(lines[i].text) {
			start = i + 1
			break
		}
	}
	var body strings.Builder
	active := false
	appendEntry := func() {
		text := squeezeSpaces(body.String())
		if active && text != "" {
			entries = append(entries, text)
		}
	}
	for i := start; i < end; i++ {
		if i == hint {
			continue
		}
		text := strings.TrimSpace(lines[i].text)
		if strings.HasPrefix(text, "⎿") && strings.Contains(text, "Queued") {
			appendEntry()
			body.Reset()
			active = false
			if strings.Contains(strings.Join(strings.Fields(strings.ToLower(nativeKeyHintText(text))), " "), "ctrl+x ctrl+s to send now") {
				sendNow = true
			}
			continue
		}
		if strings.HasPrefix(text, "❯") {
			appendEntry()
			body.Reset()
			active = true
			text = strings.TrimSpace(strings.TrimPrefix(text, "❯"))
		}
		if active {
			body.WriteString(text)
		}
	}
	appendEntry()
	return entries, sendNow, true
}

func (p *ProcSupervisor) claudeQueuedSubmission(ps *ptySession, cmd wire.TermDeliver, wasBusy bool, want, verified string) (bool, string) {
	if !wasBusy && !cmd.NativeQueue && cmd.WhenBusy != "interject" {
		return false, ""
	}
	_, queued := p.pollBox(ps, "claude-code", time.Now().Add(submitObservationWindow), func(_ string, _ bool) bool {
		queued, _ := claudeQueueState(ps.screenRaw(), want, verified)
		return queued
	})
	if !queued {
		return false, ""
	}
	return true, "native_queued"
}
