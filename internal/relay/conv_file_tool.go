package relay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/internal/officetext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/wire"
)

const conversationFilePageBytes = 64 << 10

type conversationFileRead struct {
	Name        string `json:"name"`
	Format      string `json:"format"`
	Size        int64  `json:"size"`
	Kind        string `json:"kind"`
	MimeType    string `json:"mimeType"`
	Presence    string `json:"presence"`
	ContentType string `json:"contentType"`
	Content     string `json:"content,omitempty"`
	NextOffset  int64  `json:"nextOffset,omitempty"`
	Truncated   bool   `json:"truncated"`
	Reason      string `json:"reason,omitempty"`
	// Extraction itself is capped at 1 MiB. This distinguishes that terminal cap
	// from pagination, so an agent never retries a cursor past the available text.
	TextTruncated bool `json:"textTruncated,omitempty"`
	// PagePlayback 只在 format=video 时有：用户在对话页里能不能直接播放。
	// playable = 扩展名在媒体表里且不超过上限；unsupported_format = 浏览器放不了这种格式；too_large = 超过 512 MB。
	// 只按扩展名与大小判断，编码层面放不了（如部分 HEVC）要到浏览器里才知道。
	PagePlayback string `json:"pagePlayback,omitempty"`
}

// pagePlaybackOf 是 PagePlayback 的唯一算法。
func pagePlaybackOf(name string, size int64) string {
	if k, _ := wire.MediaPreviewMIME(name); k != wire.FilePreviewKindVideo {
		return "unsupported_format"
	}
	if size > wire.MaxMediaPreviewBytes {
		return "too_large"
	}
	return "playable"
}

func (a *App) readConversationFile(ctx context.Context, owner string, raw json.RawMessage) (any, error) {
	var p struct {
		SessionID string `json:"sessionId"`
		Path      string `json:"path"`
		Offset    int64  `json:"offset"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil || p.SessionID == "" || p.Path == "" || p.Offset < 0 || p.Offset > wire.MaxAttachmentBytes || !portableAbsolutePath(p.Path) || strings.ContainsAny(p.Path, "\x00\r\n") {
		return nil, errors.New("invalid_arguments")
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Minute)
	defer cancel()
	s, live := a.sessions.Get(p.SessionID)
	var items []wire.ConvItem
	var archivedV2 bool
	if live {
		if !a.ownsMachine(owner, s.MachineID) || !a.sessionAccessibleTo(owner, p.SessionID) {
			return nil, errors.New("not_found")
		}
	} else {
		rec, state, code := a.recordForActor(ctx, owner, p.SessionID)
		if code != "" || rec == nil {
			return nil, errors.New("not_found")
		}
		s = Session{ID: p.SessionID, MachineID: rec.MachineID, Workspace: rec.Workspace}
		items = rec.Items
		archivedV2 = state.Version == convArchiveVersion
		if !a.ownsMachine(owner, s.MachineID) {
			return nil, errors.New("not_found")
		}
	}
	if caller, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential); ok && !a.agentMachineAllowed(caller, s.MachineID) {
		return nil, errors.New("scope_denied")
	}
	name := path.Base(strings.ReplaceAll(p.Path, "\\", "/"))
	kind, mime := wire.PreviewKindOf(name)
	out := conversationFileRead{Name: name, Format: wire.FileFormatOf(name), Kind: kind, MimeType: mime, Presence: wire.ConvFileUnknown, ContentType: "none"}
	none := func(reason, presence string) (any, error) {
		out.Reason, out.Presence = reason, presence
		if out.Format == wire.FileFormatVideo {
			out.PagePlayback = pagePlaybackOf(name, out.Size)
		}
		return out, nil
	}
	// An offline live conversation cannot supply a fresh snapshot. Do not dispatch
	// a filesystem read or claim that an unverified path is present.
	if live && s.EndedAt == nil && !a.hub.DaemonOnline(s.MachineID) {
		return none("machine_offline", wire.ConvFileMachineOffline)
	}
	if live {
		var before int64
		for {
			snap, _, code := a.navToolSnapshot(ctx, owner, wire.ConvSnapshotRequest{SessionID: p.SessionID, BeforeSeq: before, Limit: 200})
			if code != "" {
				return nil, errors.New(code)
			}
			if slices.Contains(conversationFilePaths(snap.Items), p.Path) {
				items = snap.Items
				break
			}
			if !snap.More || snap.OlderSeq <= 0 || before > 0 && snap.OlderSeq >= before {
				break
			}
			before = snap.OlderSeq
		}
	}
	appeared := slices.Contains(conversationFilePaths(items), p.Path)
	if archivedV2 {
		db := a.sqlDB()
		if db == nil {
			return nil, errors.New("not_found")
		}
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conv_paths WHERE session_id=? AND path_hash=?)`, p.SessionID, sha256Hex([]byte(p.Path))).Scan(&appeared); err != nil {
			return nil, errors.New("not_found")
		}
	}
	if !appeared {
		return nil, errors.New("path_not_in_conversation")
	}
	if !a.hub.DaemonOnline(s.MachineID) {
		return none("machine_offline", wire.ConvFileMachineOffline)
	}
	root, _, rootOK := cleanWorkspacePathKeepingCase(s.Workspace)
	target, _, targetOK := cleanWorkspacePathKeepingCase(p.Path)
	rootKey, rootValid := cleanPortableWorkspacePath(s.Workspace)
	targetKey, targetValid := cleanPortableWorkspacePath(p.Path)
	if !rootOK || !targetOK || !rootValid || !targetValid || targetKey == rootKey || !portableWorkspaceContains(rootKey, targetKey) {
		return none("outside_workspace", wire.ConvFileOutside)
	}
	// Keys use the platform's case rules; preserve the requested spelling on wire.
	rel := strings.Join(strings.Split(target, "/")[len(strings.Split(strings.TrimSuffix(root, "/"), "/")):], "/")
	if _, allowed := a.fileGuardPolicy(owner, s.MachineID, s.Workspace, "file.read"); !allowed {
		return nil, errors.New("scope_denied")
	}
	if !a.hub.DaemonSupportsFileReadExtract(s.MachineID) {
		return none("machine_update_required", wire.ConvFileUnknown)
	}
	reqID := uuid.NewString()
	replies := make(chan wire.Frame, 1)
	if !a.fileReqs.recordAgent(reqID, owner, s.MachineID, s.Workspace, func(f wire.Frame) {
		select {
		case replies <- f:
		default:
		}
	}) {
		return nil, errors.New("request_unavailable")
	}
	defer a.fileReqs.consume(reqID)
	a.onFileReadRequest(owner, wire.FileReadRequest{ReqID: reqID, MachineID: s.MachineID, Root: s.Workspace, RelPath: rel, Extract: true, OfficeKinds: true, MaxBytes: wire.MaxAttachmentBytes}, "read_conversation_file "+p.Path)
	select {
	case frame := <-replies:
		var resp wire.FileReadResponse
		if frame.Type != wire.TypeFileReadResponse || frame.Decode(&resp) != nil {
			return none("extract_failed", wire.ConvFileUnknown)
		}
		out.Size = resp.Size
		if resp.Status != wire.FileStatusOK {
			switch resp.Error {
			case wire.FileReadErrorNotFound:
				return none("file_missing", wire.ConvFileMissing)
			case "file_transfer_too_large":
				return none("too_large", wire.ConvFilePresent)
			case wire.FileReadErrorMachineUnavailable:
				return none("machine_offline", wire.ConvFileMachineOffline)
			default:
				return none("extract_failed", wire.ConvFileUnknown)
			}
		}
		out.Presence = wire.ConvFilePresent
		if resp.Binary || !resp.Extracted && resp.Kind != "" && resp.Kind != wire.FilePreviewKindHTML {
			return none("unsupported_format", wire.ConvFilePresent)
		}
		if !conversationTextFormat(name, resp.Extracted) {
			return none("unsupported_format", wire.ConvFilePresent)
		}
		if resp.Mode != wire.FileModePresigned || resp.Ref == "" {
			return none("extract_failed", wire.ConvFileUnknown)
		}
		size := resp.Size
		if resp.Extracted {
			size = resp.TextSize
			if size > officetext.MaxTextBytes {
				return none("extract_failed", wire.ConvFileUnknown)
			}
		}
		if size < 0 || size > wire.MaxAttachmentBytes || p.Offset > size {
			return nil, errors.New("invalid_arguments")
		}
		stream, ok := a.archiveStore.(archiveStreamStore)
		if !ok {
			return none("extract_failed", wire.ConvFileUnknown)
		}
		reader, err := stream.Open(ctx, fileXferKey(archiveUserID(owner), resp.Ref))
		if err != nil {
			return none("extract_failed", wire.ConvFileUnknown)
		}
		defer reader.Close()
		if _, err = io.CopyN(io.Discard, reader, p.Offset); err != nil {
			return none("extract_failed", wire.ConvFileUnknown)
		}
		data, err := io.ReadAll(io.LimitReader(reader, min(int64(conversationFilePageBytes+utf8.UTFMax), size-p.Offset)))
		if err != nil {
			return none("extract_failed", wire.ConvFileUnknown)
		}
		// A caller-provided offset must begin at a UTF-8 character boundary.
		n := min(len(data), conversationFilePageBytes)
		if n < len(data) {
			for n > 0 && !utf8.RuneStart(data[n]) {
				n--
			}
		}
		if !utf8.Valid(data[:n]) || int64(len(data)) < min(int64(conversationFilePageBytes), size-p.Offset) {
			return none("extract_failed", wire.ConvFileUnknown)
		}
		out.ContentType = "text"
		if resp.Extracted {
			out.ContentType = "extracted_text"
		}
		out.Content = string(data[:n])
		out.Truncated = p.Offset+int64(n) < size
		out.TextTruncated = resp.TextTruncated
		if out.Truncated {
			out.NextOffset = p.Offset + int64(n)
		}
		if out.Format == wire.FileFormatVideo {
			out.PagePlayback = pagePlaybackOf(name, out.Size)
		}
		return out, nil
	case <-ctx.Done():
		return none("extract_failed", wire.ConvFileUnknown)
	}
}

func conversationTextFormat(name string, extracted bool) bool {
	if extracted {
		return true
	}
	switch wire.FileFormatOf(name) {
	case wire.FileFormatWord, wire.FileFormatSlides, wire.FileFormatArchive, wire.FileFormatImage, wire.FileFormatPDF, wire.FileFormatAudio, wire.FileFormatVideo:
		return false
	case wire.FileFormatSheet:
		ext := strings.ToLower(path.Ext(name))
		return ext == ".csv" || ext == ".tsv"
	}
	return true
}
