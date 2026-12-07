package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lumenlanai/kite/wire"
)

// Only native-record image references enter seen. Pins survive replay/restart so
// rereading an old record cannot bless a symlink's new target.
type convImageReferences struct {
	mu     sync.Mutex
	seen   map[string]bool
	pins   map[string]string
	loaded bool
	failed bool
}

func conversationImagePath(path, workspace string) string {
	if strings.ContainsAny(path, "\x00\r\n") {
		return ""
	}
	for _, part := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return ""
		}
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(workspace, path)
	}
	if !filepath.IsAbs(path) {
		return ""
	}
	return filepath.Clean(path)
}

// Reuse the archive upload's hidden/credential guard, allowing only the three
// image-storage directories that need this exception (.codex, .claude, uploads).
func conversationImageSensitive(path string) bool {
	for _, part := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }) {
		switch strings.ToLower(part) {
		case ".codex", ".claude", dossierUploadsDir:
			continue
		}
		if dossierHiddenSegment(part, false) != "" {
			return true
		}
		switch strings.ToLower(part) {
		case "credentials", "credentials.json", "auth.json", "id_rsa", "id_ed25519":
			return true
		}
	}
	return false
}

func (s *ptySession) noteConvImages(item *wire.ConvItem) {
	if item == nil {
		return
	}
	var paths []string
	if item.Kind == wire.ConvKindAction && item.State == wire.ConvActionDone && item.Image != nil {
		paths = append(paths, item.Image.Path)
	}
	if item.Kind == wire.ConvKindUser {
		for _, att := range item.Attachments {
			if att.Kind == "image" {
				paths = append(paths, att.Path)
			}
		}
	}
	for _, path := range paths {
		s.pinConvImage(path)
	}
}

func (s *ptySession) pinConvImage(path string) {
	if path == "" {
		return
	}
	path = conversationImagePath(path, s.workspace)
	if path == "" || conversationImageSensitive(path) {
		return
	}
	r := &s.convImages
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == nil {
		r.seen = map[string]bool{}
	}
	r.seen[path] = true
	if !r.loaded {
		r.loaded = true
		r.pins = map[string]string{}
	}
	if r.failed || r.pins[path] != "" {
		return
	}
	if !convLedgerSafeName(s.sessionID) || convLedgerDir() == "" {
		r.failed = true
		return
	}
	key := sha256.Sum256([]byte(path))
	pinFile := filepath.Join(convLedgerDir(), s.sessionID+"-image-"+hex.EncodeToString(key[:])+".jsonl")
	// The existing per-session ledger pruning also expires old image pins.
	data, err := os.ReadFile(pinFile)
	if err == nil {
		var pin struct{ Path, Real string }
		if json.Unmarshal(data, &pin) != nil || pin.Path != path || !filepath.IsAbs(pin.Real) {
			r.failed = true
			return
		}
		r.pins[path] = pin.Real
		return
	}
	if !errors.Is(err, os.ErrNotExist) {
		r.failed = true
		return
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || conversationImageSensitive(real) {
		return
	}
	data, err = json.Marshal(struct{ Path, Real string }{path, real})
	if err != nil {
		return
	}
	if os.MkdirAll(convLedgerDir(), 0700) != nil {
		r.failed = true
		return
	}
	f, err := os.OpenFile(pinFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		r.failed = true
		return
	}
	_, writeErr := f.Write(data)
	syncErr := f.Sync()
	closeErr := f.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		r.failed = true
		return
	}
	r.pins[path] = real
}

// Muted catch-up does not emit deltas. Read the same local projection in bounded
// windows once catch-up/replay completes, without relying on a browser snapshot.
func (s *ptySession) noteSnapshotImages() {
	if s.convProj == nil {
		return
	}
	var before int64
	for {
		snap := s.convProj.Snapshot(wire.ConvSnapshotRequest{BeforeSeq: before, Limit: 1000})
		for i := range snap.Items {
			s.noteConvImages(&snap.Items[i])
		}
		if !snap.More || snap.OlderSeq <= 0 || before > 0 && snap.OlderSeq >= before {
			return
		}
		before = snap.OlderSeq
	}
}

func (l *RelayLink) openConversationImage(req wire.FileReadRequest) (*os.File, string, error) {
	deny := func() (*os.File, string, error) { return nil, "", errors.New(wire.FileReadErrorFailed) }
	if l.sup == nil || req.WorkspacePolicy == nil || !filepath.IsAbs(req.RelPath) || req.Extract {
		return deny()
	}
	l.sup.mu.Lock()
	s, ok := l.sup.sessions[req.SessionID].(*ptySession)
	l.sup.mu.Unlock()
	if !ok || s.workspace != req.Root {
		return deny()
	}
	if _, err := canonicalWorkspaceWithinPolicy(s.workspace, req.WorkspacePolicy); err != nil {
		return deny()
	}
	path := conversationImagePath(req.RelPath, s.workspace)
	if path == "" || conversationImageSensitive(path) {
		return deny()
	}
	r := &s.convImages
	r.mu.Lock()
	pin, seen, failed := r.pins[path], r.seen[path], r.failed
	r.mu.Unlock()
	if failed || !seen || pin == "" {
		return deny()
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real != pin || conversationImageSensitive(real) {
		return deny()
	}
	// Policy constrains the actual image directory too, not only the conversation cwd.
	if _, err := canonicalWorkspaceWithinPolicy(filepath.Dir(real), req.WorkspacePolicy); err != nil {
		return deny()
	}
	var mime string
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		mime = "image/png"
	case ".jpg", ".jpeg":
		mime = "image/jpeg"
	case ".gif":
		mime = "image/gif"
	case ".webp":
		mime = "image/webp"
	default:
		return deny()
	}
	f, err := os.Open(real)
	if err != nil {
		return nil, "", err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > wire.MaxMediaPreviewBytes {
		f.Close()
		return deny()
	}
	var header [512]byte
	n, err := f.Read(header[:])
	if err != nil && !errors.Is(err, io.EOF) || http.DetectContentType(header[:n]) != mime {
		f.Close()
		return deny()
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return deny()
	}
	return f, mime, nil
}
