package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) agentRemoteFile(ctx context.Context, c agentCredential, tool string, raw json.RawMessage) (any, error) {
	var p struct {
		Machine string  `json:"machineId"`
		Path    string  `json:"path"`
		Content *string `json:"content"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if len(raw) > 100000 || d.Decode(&p) != nil || d.Decode(new(any)) != io.EOF || p.Path == "" || portableAbsolutePath(p.Path) || strings.ContainsAny(p.Path, "\x00\r\n") {
		return nil, errors.New("invalid_arguments")
	}
	if tool == "kite_put_remote_file" && p.Content == nil || tool == "kite_read_remote_file" && p.Content != nil {
		return nil, errors.New("invalid_arguments")
	}
	p.Machine, _ = a.resolveTargetAlias(c.Owner, p.Machine)
	if !a.agentMachineAllowed(c, p.Machine) {
		return nil, errors.New("machine_denied")
	}
	_, ok := a.registry.Get(p.Machine)
	if !ok {
		return nil, errors.New("not_found")
	}
	// 根目录在请求创建时解析一次：审批命令、请求登记、权限校验、最终下发都用这个冻结值。
	// 等待批准期间默认目录被改，批准后仍按冻结目录重核当前权限（不在范围就拒绝、要求重新申请），绝不改投新目录。
	root := a.defaultWorkspaceFor(p.Machine)
	id, err := ids.Random("af_")
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Minute)
	defer cancel()
	results := make(chan any, 1)
	send := func(v any) {
		select {
		case results <- v:
		default:
		}
	}
	w := remoteWriteReq{reqID: id, originMachine: c.ID, target: p.Machine, claimedActor: c.Name, external: &c, externalContext: ctx, targetPath: p.Path, root: root, pathRelative: true, command: p.Path, action: wire.RemoteActionFileRead, auditKind: remoteAuditKind(wire.RemoteActionFileRead),
		snap: PendingSnapshot{Path: snapOf(p.Path), ResolvedWorkdir: snapOf(root)}}
	if tool == "kite_put_remote_file" {
		w.action = wire.RemoteActionFilePut
		w.auditKind = remoteAuditKind(w.action)
	}
	w.reply = func(status, _ string) { send(map[string]any{"status": status}) }
	w.externalDispatch = func() {
		reply := func(f wire.Frame) {
			if tool == "kite_put_remote_file" {
				var v wire.FileWriteResponse
				if f.Decode(&v) != nil {
					send(map[string]any{"status": "error"})
					return
				}
				send(map[string]any{"status": v.Status})
				return
			}
			var v wire.FileReadResponse
			if f.Decode(&v) != nil {
				send(map[string]any{"status": "error"})
				return
			}
			data, e := base64.StdEncoding.DecodeString(v.ContentB64)
			if v.Status == wire.FileStatusOK && v.Mode == wire.FileModePresigned && v.Ref != "" {
				stream, supported := a.archiveStore.(archiveStreamStore)
				if !supported {
					send(map[string]any{"status": "inline_content_unavailable"})
					return
				}
				reader, openErr := stream.Open(ctx, fileXferKey(archiveUserID(c.Owner), v.Ref))
				if openErr == nil {
					data, e = io.ReadAll(io.LimitReader(reader, 65537))
					_ = reader.Close()
				} else {
					e = openErr
				}
			} else if v.Status == wire.FileStatusOK && !v.Binary {
				e = errors.New("file_transfer_unavailable")
			}

			if e != nil || v.Binary {
				send(map[string]any{"status": "inline_content_unavailable", "size": v.Size})
				return
			}
			truncated := len(data) > 65536 || v.Size > 65536
			if len(data) > 65536 {
				data = data[:65536]
				for i := 0; i < 3 && len(data) > 0 && !utf8.Valid(data); i++ {
					data = data[:len(data)-1]
				}
			}
			if !utf8.Valid(data) {
				send(map[string]any{"status": "inline_content_unavailable", "size": v.Size})
				return
			}

			send(map[string]any{"status": v.Status, "content": string(data), "size": v.Size, "truncated": truncated})
		}
		if !a.fileReqs.recordAgent(id, c.Owner, p.Machine, root, reply) {
			send(map[string]any{"status": "request_unavailable"})
			return
		}
		a.auditRemote(w.auditKind, c.ID, c.Name, p.Machine, w.action, p.Path, "dispatched", "")
		if tool == "kite_put_remote_file" {
			mode, ref, putURL := a.mintFileReadXferSlot(c.Owner, fileXferDefaultContentType, "", true, ext.TeamFileWorkspace)
			if mode != wire.FileModePresigned || putURL == "" {
				send(map[string]any{"status": "file_transfer_unavailable"})
				return
			}
			data := []byte(*p.Content)
			if err := a.archiveStore.Put(ctx, fileXferKey(archiveUserID(c.Owner), ref), data, fileXferDefaultContentType); err != nil {
				send(map[string]any{"status": "file_transfer_unavailable"})
				return
			}
			sum := sha256.Sum256(data)
			a.onFileWriteRequest(c.Owner, wire.FileWriteRequest{ReqID: id, MachineID: p.Machine, Root: root, RelPath: p.Path, Mode: mode, Ref: ref, Digest: hex.EncodeToString(sum[:])})
		} else {
			a.onFileReadRequest(c.Owner, wire.FileReadRequest{ReqID: id, MachineID: p.Machine, Root: root, RelPath: p.Path})
		}
	}
	contentHash := ""
	if p.Content != nil {
		contentHash = digest.SHA256Hex(*p.Content)
	}
	canonical, _ := json.Marshal(map[string]string{"path": p.Path, "contentHash": contentHash, "root": root})
	w.command = string(canonical)
	a.dispatchRemoteWrite(w)
	defer a.parkedRemote.dropReqID(id)
	defer a.fileReqs.consume(id)
	select {
	case result := <-results:
		return result, nil
	case <-ctx.Done():
		return nil, agentRequestContextError(ctx)
	}
}
