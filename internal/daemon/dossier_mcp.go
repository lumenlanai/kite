package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/google/uuid"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// dossier_mcp.go —— 行动档案工具在会话内本地 MCP 的转发（牵线 J3）。
//
// 十一件工具原样转给 relay（守门、预览票、审计都在那边）。唯一的本地加工是 put_action_doc 的 localPath：
// 文件字节从对话工作区、本仓库的 git 工作树或配置的 worktree 根读出；拒绝隐藏路径、穿越及 symlink 逃逸。
// 小文本直接换成 content，大文件 / 二进制分块上传到 relay 暂存，再用 uploadId 引用——字节不经过模型上下文。

const (
	dossierLocalFileMax = 8 << 20   // 与 relay 的单文件上限一致
	dossierInlineMax    = 384 << 10 // 原文不超过且是干净 UTF-8 文本，才考虑直接当 content
	// 编码之后的 content 不超过它才内联：单次调用上限 700 KB，留足信封与其它参数的余量。
	dossierInlineEncodedMax = 480 << 10
	dossierUploadChunkSz    = 192 << 10 // 与 relay 的 docUploadChunkBytes 一致
)

// dossierLocalFileReader 由能读本机会话工作目录文件的发起方实现（RelayLink）；单测桩可不实现。
type dossierLocalFileReader interface {
	ReadLocalFileForDossier(sessionID, path string) ([]byte, error)
}

// ReadLocalFileForDossier reads a regular file from the session workspace, another worktree
// of the same git repository or the configured worktree root (<= 8 MiB); relative paths use the session workspace.
func (l *RelayLink) ReadLocalFileForDossier(sessionID, path string) ([]byte, error) {
	root, ok := "", false
	if l.sup != nil {
		root, ok = l.sup.sessionWorkspace(sessionID)
	}
	if !ok || root == "" {
		return nil, errors.New("找不到这个对话的工作目录，无法按路径读文件")
	}
	worktreeRoot := ""
	if l.cfg != nil {
		worktreeRoot = l.cfg.WorktreeRoot
	}
	return readDossierLocalFile(root, worktreeRoot, path)
}

func (s *mcpServer) callDossierTool(ctx context.Context, name string, arguments json.RawMessage) toolResult {
	sessionID := mcpSessionIDFrom(ctx)
	if sessionID == "" {
		return textResult("会话工具需要对话上下文", true)
	}
	if name == "kite_begin_storage_upload" {
		var args map[string]json.RawMessage
		if json.Unmarshal(arguments, &args) == nil && args["localPath"] != nil {
			return s.callStorageLocalUpload(ctx, sessionID, args)
		}
	}
	if name == sessiontools.PutActionDoc {
		prepared, err := s.prepareDossierDoc(ctx, sessionID, arguments)
		if err != nil {
			return textResult("会话工具调用失败："+err.Error(), true)
		}
		arguments = prepared
	}
	return s.callActionTool(ctx, sessiontools.LoopMethod(name), arguments)
}

// prepareDossierDoc 处理 put_action_doc 的 localPath。没有 localPath 原样返回。
func (s *mcpServer) prepareDossierDoc(ctx context.Context, sessionID string, arguments json.RawMessage) (json.RawMessage, error) {
	var env map[string]json.RawMessage
	if json.Unmarshal(arguments, &env) != nil {
		return arguments, nil // 交给 relay 去报参数错误
	}
	rawPath, has := env["localPath"]
	if !has {
		return arguments, nil
	}
	var path string
	if json.Unmarshal(rawPath, &path) != nil || path == "" {
		return nil, errors.New("localPath 必须是非空字符串")
	}
	if _, c := env["content"]; c {
		return nil, errors.New("content 与 localPath 只给其一")
	}
	if _, u := env["uploadId"]; u {
		return nil, errors.New("localPath 不能与 uploadId 同用")
	}
	reader, ok := s.del.(dossierLocalFileReader)
	if !ok {
		return nil, errors.New("这台电脑的云鸢暂不能上传本地文件，请把文本放进 content")
	}
	data, err := reader.ReadLocalFileForDossier(sessionID, path)
	if err != nil {
		return nil, err
	}
	delete(env, "localPath")
	// 按**编码之后**的长度决定内联还是分块：JSON 转义会把换行、引号、控制字符撑大（不转义 < > & 之后仍可能翻倍），
	// 原文再小，编码后也可能超过单次调用的上限。
	if len(data) <= dossierInlineMax && utf8.Valid(data) && !containsNUL(data) {
		if encoded, err := marshalNoHTMLEscape(string(data)); err == nil && len(encoded) <= dossierInlineEncodedMax {
			env["content"] = encoded
			return marshalNoHTMLEscape(env)
		}
	}
	id := uuid.NewString()
	if err := s.uploadDossierChunks(ctx, sessionID, id, data); err != nil {
		return nil, err
	}
	env["uploadId"], _ = json.Marshal(id)
	return json.Marshal(env)
}

func marshalNoHTMLEscape(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return json.RawMessage(bytes.TrimRight(buf.Bytes(), "\n")), nil
}

func containsNUL(b []byte) bool {
	for _, c := range b {
		if c == 0 {
			return true
		}
	}
	return false
}

func (s *mcpServer) uploadDossierChunks(ctx context.Context, sessionID, id string, data []byte) error {
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	total := (len(data) + dossierUploadChunkSz - 1) / dossierUploadChunkSz
	for i := 0; i < total; i++ {
		end := min((i+1)*dossierUploadChunkSz, len(data))
		args, _ := json.Marshal(map[string]any{
			"uploadId": id, "index": i, "total": total, "size": len(data), "sha256": digest,
			"data": base64.StdEncoding.EncodeToString(data[i*dossierUploadChunkSz : end]),
		})
		resp, err := s.del.ActionCall(ctx, sessionID, sessiontools.MethodPutActionDocChunk, args)
		if err != nil {
			return fmt.Errorf("上传失败：%s", humanTransportErr(err))
		}
		if resp.Status != wire.ActionToolStatusOK {
			msg := resp.Message
			if msg == "" {
				msg = resp.ErrorCode
			}
			return fmt.Errorf("上传失败：%s", msg)
		}
	}
	return nil
}
