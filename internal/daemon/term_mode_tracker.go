package daemon

import "github.com/lumenlanai/kite/lib/termsnap"

type termModeTracker struct {
	inner *termsnap.ModeTracker
	seen  map[int]bool
}

func newTermModeTracker(rows ...int) *termModeTracker {
	inner := termsnap.NewModeTracker(rows...)
	return &termModeTracker{inner: inner, seen: inner.Seen()}
}
func (t *termModeTracker) cursorVisible() bool { return t == nil || t.inner.CursorVisible() }
func (t *termModeTracker) resize(rows int)     { t.inner.Resize(rows) }
func (t *termModeTracker) clone() *termModeTracker {
	if t == nil {
		return nil
	}
	inner := t.inner.Clone()
	return &termModeTracker{inner: inner, seen: inner.Seen()}
}
func (t *termModeTracker) scan(data []byte)       { t.inner.Scan(data); t.seen = t.inner.Seen() }
func (t *termModeTracker) bracketedPasteOn() bool { return t != nil && t.inner.BracketedPasteOn() }
func (t *termModeTracker) inAltScreen() bool      { return t.inner.InAltScreen() }
func (t *termModeTracker) restoreSeq() string     { return t.inner.RestoreSeq() }
func (t *termModeTracker) restoreSeqLive() string { return t.inner.RestoreSeqLive() }
