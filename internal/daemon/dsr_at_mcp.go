package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"path/filepath"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

var errATAttachmentNeedsSession = errors.New("请在对话中使用附件")

type atUploadSource interface {
	UploadATAttachment(context.Context, string, string, string) (json.RawMessage, error)
}

func atMCPTools() []mcpTool {
	var out []mcpTool
	for _, tool := range sessiontools.ATAttachmentTools(true) {
		if tool.Name == sessiontools.ATStageAttachment || tool.Name == sessiontools.ATUploadAttachment {
			out = append(out, mcpTool{Name: tool.Name, Description: tool.Description, InputSchema: tool.InputSchema, Annotations: tool.Annotations})
		}
	}
	return out
}

func (s *mcpServer) callATAttachment(ctx context.Context, tool string, raw json.RawMessage) toolResult {
	var args struct {
		SourcePath string `json:"sourcePath"`
		SessionID  string `json:"sessionId"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) > 8192 || decoder.Decode(&args) != nil || decoder.Decode(new(any)) != io.EOF || args.SourcePath == "" || (tool == sessiontools.ATUploadAttachment && args.SessionID == "") || (tool == sessiontools.ATStageAttachment && args.SessionID != "") {
		return textResult("附件参数无效", true)
	}
	sid := mcpSessionIDFrom(ctx)
	uploader, ok := s.del.(atUploadSource)
	if sid == "" {
		return textResult(errATAttachmentNeedsSession.Error(), true)
	}
	if !ok {
		return textResult("当前对话不能上传附件", true)
	}
	data, err := uploader.UploadATAttachment(ctx, sid, args.SourcePath, args.SessionID)
	if errors.Is(err, errATAttachmentNeedsSession) {
		return textResult(errATAttachmentNeedsSession.Error(), true)
	}
	if err != nil {
		return textResult("附件上传失败："+humanTransportErr(err), true)
	}
	var result any
	if json.Unmarshal(data, &result) != nil {
		return textResult("附件上传结果无效", true)
	}
	output := textResult(string(data), false)
	output.StructuredContent = result
	return output
}

// UploadATAttachment streams file content through an expiring object slot; the
// action control frames contain metadata only.
func (l *RelayLink) UploadATAttachment(ctx context.Context, sid, source, target string) (json.RawMessage, error) {
	if l.sup == nil {
		return nil, errATAttachmentNeedsSession
	}
	root, ok := l.sup.sessionWorkspace(sid)
	if !ok {
		return nil, errATAttachmentNeedsSession
	}
	f, err := openDossierLocalFile(root, source, wire.AttachmentMaxBytes)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, wire.AttachmentMaxBytes+1))
	if err != nil || int64(len(data)) > wire.AttachmentMaxBytes {
		return nil, errors.New("file_transfer_unavailable")
	}
	name := filepath.Base(source)
	mediaType := mime.TypeByExtension(filepath.Ext(name))
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	sum := sha256.Sum256(data)
	args, _ := json.Marshal(map[string]any{"name": name, "mime": mediaType, "size": len(data), "digest": hex.EncodeToString(sum[:]), "targetSessionId": target})
	prepared, err := l.ActionCall(ctx, sid, "at_prepare_attachment", args)
	if err != nil {
		return nil, err
	}
	if prepared.Status != wire.ActionToolStatusOK {
		return nil, errors.New(prepared.ErrorCode)
	}
	var slot struct {
		StagedID string `json:"stagedId"`
		PutURL   string `json:"putUrl"`
	}
	if json.Unmarshal(prepared.Data, &slot) != nil || slot.StagedID == "" || slot.PutURL == "" {
		return nil, errors.New("file_transfer_unavailable")
	}
	if err := l.httpPutURLContext(ctx, slot.PutURL, mediaType, data); err != nil {
		return nil, err
	}
	finish, _ := json.Marshal(map[string]any{"stagedId": slot.StagedID, "targetSessionId": target})
	response, err := l.ActionCall(ctx, sid, "at_finish_attachment", finish)
	if err != nil {
		return nil, err
	}
	if response.Status != wire.ActionToolStatusOK {
		return nil, errors.New(response.ErrorCode)
	}
	return response.Data, nil
}
