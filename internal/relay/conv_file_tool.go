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

// conversationLocalFile is a validated conversation file on its source daemon.
type conversationLocalFile struct {
	name, root, rel, machine string
	policy                   *wire.WorkspacePolicy
}

// resolveConversationFileLocal runs the same access and workspace checks as
// readConversationFile and returns the file's source daemon and workspace
// relative path for same-machine extraction.
func (a *App) resolveConversationFileLocal(ctx context.Context, owner, sessionID, filePath string) (conversationLocalFile, string) {
	var out conversationLocalFile
	if sessionID == "" || filePath == "" || strings.ContainsAny(filePath, "\x00\r\n") || !portableAbsolutePath(filePath) {
		return out, "invalid_arguments"
	}
	s, live := a.sessions.Get(sessionID)
	var items []wire.ConvItem
	var archivedV2 bool
	if live {
		if !a.ownsMachine(owner, s.MachineID) || !a.sessionAccessibleTo(owner, sessionID) {
			return out, "not_found"
		}
	} else {
		rec, state, code := a.recordForActor(ctx, owner, sessionID)
		if code != "" || rec == nil {
			return out, "not_found"
		}
		s = Session{ID: sessionID, MachineID: rec.MachineID, Workspace: rec.Workspace}
		items = rec.Items
		archivedV2 = state.Version == convArchiveVersion
		if !a.ownsMachine(owner, s.MachineID) {
			return out, "not_found"
		}
	}
	if caller, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential); ok && !a.agentMachineAllowed(caller, s.MachineID) {
		return out, "scope_denied"
	}
	if live && s.EndedAt == nil && !a.hub.DaemonOnline(s.MachineID) {
		return out, "machine_offline"
	}
	if live {
		var before int64
		for {
			snap, _, code := a.navToolSnapshot(ctx, owner, wire.ConvSnapshotRequest{SessionID: sessionID, BeforeSeq: before, Limit: 200})
			if code != "" {
				return out, code
			}
			if slices.Contains(conversationFilePaths(snap.Items), filePath) {
				items = snap.Items
				break
			}
			if !snap.More || snap.OlderSeq <= 0 || before > 0 && snap.OlderSeq >= before {
				break
			}
			before = snap.OlderSeq
		}
	}
	appeared := slices.Contains(conversationFilePaths(items), filePath)
	if archivedV2 {
		db := a.sqlDB()
		if db == nil {
			return out, "not_found"
		}
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conv_paths WHERE session_id=? AND path_hash=?)`, sessionID, sha256Hex([]byte(filePath))).Scan(&appeared); err != nil {
			return out, "not_found"
		}
	}
	if !appeared {
		return out, "path_not_in_conversation"
	}
	if !a.hub.DaemonOnline(s.MachineID) {
		return out, "machine_offline"
	}
	root, _, rootOK := cleanWorkspacePathKeepingCase(s.Workspace)
	target, _, targetOK := cleanWorkspacePathKeepingCase(filePath)
	rootKey, rootValid := cleanPortableWorkspacePath(s.Workspace)
	targetKey, targetValid := cleanPortableWorkspacePath(filePath)
	if !rootOK || !targetOK || !rootValid || !targetValid || targetKey == rootKey || !portableWorkspaceContains(rootKey, targetKey) {
		return out, "outside_workspace"
	}
	rel := strings.Join(strings.Split(target, "/")[len(strings.Split(strings.TrimSuffix(root, "/"), "/")):], "/")
	policy, code := a.fileGuardPolicy(owner, s.MachineID, s.Workspace, "file.read")
	if code != "" {
		return out, "scope_denied"
	}
	out = conversationLocalFile{name: path.Base(strings.ReplaceAll(filePath, "\\", "/")), root: s.Workspace, rel: rel, machine: s.MachineID, policy: policy}
	return out, ""
}

// conversationNeedsExtractor reports file formats whose text comes from an
// installed file handler rather than the core text path.
func conversationNeedsExtractor(name string) bool {
	switch wire.FileFormatOf(name) {
	case wire.FileFormatWord, wire.FileFormatSlides:
		return true
	case wire.FileFormatSheet:
		ext := strings.ToLower(path.Ext(name))
		return ext != ".csv" && ext != ".tsv"
	}
	return false
}

func (a *App) conversationSessionForFile(ctx context.Context, owner, sessionID string) (Session, bool, []wire.ConvItem, bool, error) {
	s, live := a.sessions.Get(sessionID)
	var archivedV2 bool
	if live {
		if !a.ownsMachine(owner, s.MachineID) || !a.sessionAccessibleTo(owner, sessionID) {
			return s, live, nil, archivedV2, errors.New("not_found")
		}
		return s, live, nil, archivedV2, nil
	}
	rec, state, code := a.recordForActor(ctx, owner, sessionID)
	if code != "" || rec == nil {
		return s, live, nil, archivedV2, errors.New("not_found")
	}
	s = Session{ID: sessionID, MachineID: rec.MachineID, Workspace: rec.Workspace}
	archivedV2 = state.Version == convArchiveVersion
	if !a.ownsMachine(owner, s.MachineID) {
		return s, live, nil, archivedV2, errors.New("not_found")
	}
	return s, live, rec.Items, archivedV2, nil
}

func (a *App) conversationFilePathAppeared(ctx context.Context, owner string, p struct {
	SessionID string `json:"sessionId"`
	Path      string `json:"path"`
	Offset    int64  `json:"offset"`
}, s Session, live bool, items []wire.ConvItem, archivedV2 bool) ([]wire.ConvItem, error) {
	if live {
		var before int64
		for {
			snap, _, code := a.navToolSnapshot(ctx, owner, wire.ConvSnapshotRequest{SessionID: p.SessionID, BeforeSeq: before, Limit: 200})
			if code != "" {
				return items, errors.New(code)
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
			return items, errors.New("not_found")
		}
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conv_paths WHERE session_id=? AND path_hash=?)`, p.SessionID, sha256Hex([]byte(p.Path))).Scan(&appeared); err != nil {
			return items, errors.New("not_found")
		}
	}
	if !appeared {
		return items, errors.New("path_not_in_conversation")
	}
	return items, nil
}

func (a *App) readConversationFileHandler(ctx context.Context, owner string, s Session, sessionID, filePath, name, rel string,
	offset int64, out conversationFileRead) (any, bool, error) {
	matches, err := a.addonFileHandlerMatches(ctx, owner, name, true)
	if err != nil {
		none := func(reason, presence string) (any, bool, error) {
			out.Reason, out.Presence = reason, presence
			return out, true, nil
		}
		return none("extract_failed", wire.ConvFileUnknown)
	}
	var local *addonFileHandlerMatch
	for i := range matches {
		if a.addonRunsOn(ctx, matches[i].install, s.MachineID) {
			local = &matches[i]
			break
		}
	}
	if local == nil && conversationNeedsExtractor(name) {
		out.ContentType = "binary"
		out.Reason, out.Presence = "handler_not_installed", wire.ConvFilePresent
		return out, true, nil
	}
	if local == nil {
		return nil, false, nil
	}
	if conn, online := a.hub.DaemonConn(s.MachineID); !online || conn.addonHost == nil || !conn.addonFileCap {
		out.Reason, out.Presence = "host_outdated", wire.ConvFileUnknown
		return out, true, nil
	}
	target := ""
	if local.install.multiTarget() {
		target, local.install.RunMachineID = s.MachineID, mcpNullableString(s.MachineID)
	}
	policy, code := a.fileGuardPolicy(owner, s.MachineID, s.Workspace, "file.read")
	if code != "" {
		return nil, true, errors.New("scope_denied")
	}
	callID := uuid.NewString()
	file, err := a.prepareAddonFileForHost(ctx, owner, local.install, local.handler, callID, addonFileSource{
		Name: name, LocalRoot: s.Workspace, LocalRelPath: rel, Policy: policy, SourceMachine: s.MachineID,
	})
	if err != nil {
		var problem addonProblem
		if errors.As(err, &problem) && problem.Code == "handler_not_installed" {
			out.ContentType = "binary"
			out.Reason, out.Presence = "handler_not_installed", wire.ConvFilePresent
			return out, true, nil
		}
		if errors.As(err, &problem) && problem.Code == "host_outdated" {
			out.Reason, out.Presence = "host_outdated", wire.ConvFileUnknown
			return out, true, nil
		}
		out.Reason, out.Presence = "extract_failed", wire.ConvFileUnknown
		return out, true, nil
	}
	limit := addonExtractResultMaxBytes - conversationFileEnvelopeReserve
	args, _ := json.Marshal(map[string]any{
		"source": "session_file", "sessionId": sessionID, "path": filePath,
		"offset": offset, "limit": limit,
	})
	extracted, err := a.invokeAddonExtract(ctx, addonExtractRequest{
		Owner: owner, Install: local.install, Target: target, Manifest: local.manifest, Handler: local.handler,
		Args: args, File: file, CallID: callID, SessionID: sessionID, Offset: offset, Limit: limit,
		English: a.accountAgentLocale(owner) == "en",
	})
	if err != nil {
		var problem addonProblem
		if errors.As(err, &problem) && problem.Code == "host_outdated" {
			out.Reason, out.Presence = "host_outdated", wire.ConvFileUnknown
		} else {
			out.Reason, out.Presence = "extract_failed", wire.ConvFileUnknown
		}
		return out, true, nil
	}
	if extracted.ErrorCode != "" {
		switch extracted.ErrorCode {
		case "too_large", "file_too_large":
			out.Reason, out.Presence = "too_large", wire.ConvFilePresent
		case "file_missing", "not_found":
			out.Reason, out.Presence = "file_missing", wire.ConvFileMissing
		default:
			out.Reason, out.Presence = "extract_failed", wire.ConvFileUnknown
		}
		return out, true, nil
	}
	out.Presence = wire.ConvFilePresent
	out.ContentType = "extracted_text"
	out.Content = extracted.Content
	out.Size = extracted.Size
	out.Truncated = extracted.Truncated || extracted.HasNext
	out.TextTruncated = extracted.TextTruncated
	if extracted.HasNext {
		out.NextOffset = extracted.NextOffset
	}
	// The final response envelope, including this wrapper, must fit 48 KiB.
	for {
		data, err := json.Marshal(out)
		if err != nil || len(data) <= addonExtractResultMaxBytes {
			break
		}
		if out.Content == "" {
			out.Reason, out.Presence = "extract_failed", wire.ConvFileUnknown
			out.Content, out.NextOffset, out.Truncated = "", 0, false
			break
		}
		out.Content = utf8Prefix(out.Content, len(out.Content)-1)
		out.Truncated = true
		out.NextOffset = offset + int64(len(out.Content))
	}
	return out, true, nil
}

func (a *App) readConversationFilePlain(ctx context.Context, owner string, s Session, sessionID, filePath, name, rel string,
	offset int64, out conversationFileRead) (any, error) {
	none := func(reason, presence string) (any, error) {
		out.Reason, out.Presence = reason, presence
		if out.Format == wire.FileFormatVideo {
			out.PagePlayback = pagePlaybackOf(name, out.Size)
		}
		return out, nil
	}
	if !conversationTextFormat(name, false) {
		return none("unsupported_format", wire.ConvFilePresent)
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
	a.onFileReadRequest(owner, wire.FileReadRequest{ReqID: reqID, MachineID: s.MachineID, Root: s.Workspace, RelPath: rel, MaxBytes: wire.MaxAttachmentBytes}, "read_conversation_file "+filePath)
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
		if resp.Binary || resp.Kind != "" && resp.Kind != wire.FilePreviewKindHTML || !conversationTextFormat(name, false) {
			return none("unsupported_format", wire.ConvFilePresent)
		}
		if resp.Mode != wire.FileModePresigned || resp.Ref == "" {
			return none("extract_failed", wire.ConvFileUnknown)
		}
		size := resp.Size
		if size < 0 || size > wire.MaxAttachmentBytes || offset > size {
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
		if _, err = io.CopyN(io.Discard, reader, offset); err != nil {
			return none("extract_failed", wire.ConvFileUnknown)
		}
		data, err := io.ReadAll(io.LimitReader(reader, min(int64(conversationFilePageBytes+utf8.UTFMax), size-offset)))
		if err != nil {
			return none("extract_failed", wire.ConvFileUnknown)
		}
		n := min(len(data), conversationFilePageBytes)
		if n < len(data) {
			for n > 0 && !utf8.RuneStart(data[n]) {
				n--
			}
		}
		if !utf8.Valid(data[:n]) || int64(len(data)) < min(int64(conversationFilePageBytes), size-offset) {
			return none("extract_failed", wire.ConvFileUnknown)
		}
		out.ContentType = "text"
		out.Content = string(data[:n])
		out.Truncated = offset+int64(n) < size
		if out.Truncated {
			out.NextOffset = offset + int64(n)
		}
		if out.Format == wire.FileFormatVideo {
			out.PagePlayback = pagePlaybackOf(name, out.Size)
		}
		return out, nil
	case <-ctx.Done():
		return none("extract_failed", wire.ConvFileUnknown)
	}
}

func (a *App) probeConversationFileUnsupported(ctx context.Context, owner string, s Session, filePath, name, rel string,
	out conversationFileRead) (any, error) {
	none := func(reason, presence string) (any, error) {
		out.Reason, out.Presence = reason, presence
		if out.Format == wire.FileFormatVideo {
			out.PagePlayback = pagePlaybackOf(name, out.Size)
		}
		return out, nil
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
	// Ask only for size / existence: MaxBytes=1 makes a real large file fail
	// before any upload, while a fake daemon can still report its Size.
	a.onFileReadRequest(owner, wire.FileReadRequest{ReqID: reqID, MachineID: s.MachineID, Root: s.Workspace, RelPath: rel, MaxBytes: 1}, "read_conversation_file "+filePath)
	select {
	case frame := <-replies:
		var resp wire.FileReadResponse
		if frame.Type == wire.TypeFileReadResponse && frame.Decode(&resp) == nil {
			if resp.Size > 0 {
				out.Size = resp.Size
			}
			if resp.Status != wire.FileStatusOK {
				switch resp.Error {
				case wire.FileReadErrorNotFound:
					return none("file_missing", wire.ConvFileMissing)
				case wire.FileReadErrorMachineUnavailable:
					return none("machine_offline", wire.ConvFileMachineOffline)
				}
			}
		}
		return none("unsupported_format", wire.ConvFilePresent)
	case <-ctx.Done():
		return none("extract_failed", wire.ConvFileUnknown)
	}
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
	s, live, items, archivedV2, err := a.conversationSessionForFile(ctx, owner, p.SessionID)
	if err != nil {
		return nil, err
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
	if live && s.EndedAt == nil && !a.hub.DaemonOnline(s.MachineID) {
		return none("machine_offline", wire.ConvFileMachineOffline)
	}
	if _, err := a.conversationFilePathAppeared(ctx, owner, p, s, live, items, archivedV2); err != nil {
		return nil, err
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
	rel := strings.Join(strings.Split(target, "/")[len(strings.Split(strings.TrimSuffix(root, "/"), "/")):], "/")
	if _, code := a.fileGuardPolicy(owner, s.MachineID, s.Workspace, "file.read"); code != "" {
		return nil, errors.New("scope_denied")
	}
	if handled, viaHandler, err := a.readConversationFileHandler(ctx, owner, s, p.SessionID, p.Path, name, rel, p.Offset, out); err != nil {
		return nil, err
	} else if viaHandler {
		return handled, nil
	}
	if conversationNeedsExtractor(name) {
		out.ContentType = "binary"
		return none("handler_not_installed", wire.ConvFilePresent)
	}
	if !conversationTextFormat(name, false) {
		return a.probeConversationFileUnsupported(ctx, owner, s, p.Path, name, rel, out)
	}
	return a.readConversationFilePlain(ctx, owner, s, p.SessionID, p.Path, name, rel, p.Offset, out)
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
