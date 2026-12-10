package termmark

import (
	"strings"
	"testing"
	"time"
)

func TestTrackerCommandLifecycle(t *testing.T) {
	at := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	var tracker Tracker

	tracker.Feed([]byte("typed command\r\n\x1b]7;file:///work\a"), at)
	if got := tracker.Take(at); got != nil {
		t.Fatalf("unmarked output yielded a command: %+v", got)
	}
	tracker.Feed([]byte("\x1b]133;A\a"), at)
	if got := tracker.Take(at); got == nil || got.Text != "" || got.Running || got.At != 0 || got.ExitCode != nil {
		t.Fatalf("unexpected initial prompt state: %+v", got)
	}

	// Split the command text, both terminator bytes, and the next introducer.
	start := at.Add(time.Second)
	for _, part := range []string{
		"\x1b]633;E;printf \\\\test\\x3b false;fixture-",
		"nonce\x1b", "\\\x1b", "]133;C\a",
	} {
		tracker.Feed([]byte(part), start)
	}
	got := tracker.Take(start)
	if got == nil || got.Text != "printf \\test; false" || !got.Running ||
		got.ExitCode != nil || got.At != 1777636801000 {
		t.Fatalf("unexpected running command: %+v", got)
	}

	finish := start.Add(50 * time.Millisecond)
	tracker.Feed([]byte("\x1b]133;D;7\x1b\\"), finish)
	if got := tracker.Take(finish); got != nil {
		t.Fatalf("pushed inside the one-second interval: %+v", got)
	}
	if got := tracker.Take(start.Add(time.Second)); got == nil || got.Text != "printf \\test; false" ||
		got.Running || got.ExitCode == nil || *got.ExitCode != 7 || got.At != 1777636801050 {
		t.Fatalf("unexpected completed command: %+v", got)
	}
}

func TestTrackerRedactsBeforeTruncating(t *testing.T) {
	for _, tc := range []struct{ token, prefix, want string }{
		{"xxx", "", "curl -H 'Authorization: Bearer [REDACTED:bearer]'"},
		{"fixture0123456789abcdef", strings.Repeat("文", 168), strings.Repeat("文", 168) + "curl -H 'Authorization: Bearer ["},
		{"xxx", strings.Repeat("文", 201), strings.Repeat("文", 200)},
	} {
		var tracker Tracker
		at := time.Now()
		tracker.Feed([]byte("\x1b]633;E;"+tc.prefix+"curl -H 'Authorization: Bearer "+tc.token+"';nonce\a\x1b]633;C\a"), at)
		if got := tracker.Take(at); got == nil || got.Text != tc.want {
			t.Fatalf("redacted command: got %+v, want %q", got, tc.want)
		}
	}
}

func TestTrackerRecoversAfterOversizedOSC(t *testing.T) {
	var tracker Tracker
	at := time.Now()
	tracker.Feed([]byte("\x1b]633;E;"+strings.Repeat("x", 66000)+"\a\x1b]133;C\a"), at)
	if got := tracker.Take(at); got != nil {
		t.Fatalf("oversized OSC produced a command: %+v", got)
	}
	tracker.Feed([]byte("\x1b]633;E;pwd\a\x1b]133;C\a\x1b]133;D;0\a"), at)
	if got := tracker.Take(at); got == nil || got.Text != "pwd" || got.Running || got.ExitCode == nil || *got.ExitCode != 0 {
		t.Fatalf("unexpected command after oversized OSC: %+v", got)
	}
}
