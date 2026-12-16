package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/lib/release"
	"github.com/lumenlanai/kite/wire"
)

// remote_file_initiate.go —— 跨机文件传输的**发起方**（daemon-A 侧）。
//
// put：① 向 relay 申请会话作用域上传槽（slot up）→ ② 内容直传 OSS 预签名 PUT→
// ③ 发 remote.file.put.request（小控制帧）→ relay 授权 + 铸 GET → 目标机拉字节沙箱落盘 → 回投结果。
// read：① 发 remote.file.read.request → relay 授权 + 铸上传槽路由目标机 → 目标机读文件上传中转位 →
// ② 发 slot(down) 铸 GET → ③ 下载内容 + digest 校验。
//
// 内容入口有两个：RemotePutFile 收调用方给的字节（agent 现写的短文本走这条），
// RemotePutFileFrom 由 daemon 自己开盘读本机文件（二进制 / 大产物走这条——那些字节不经过模型输出）。
// 读方向对称：RemoteReadFile 把内容交回调用方展示，RemoteReadFileTo 直接落本机盘、内容不进对话。
//
// 文件内容不进入 relay 或 PTY 字节流，避免内联 base64 拖慢终端渲染；
// daemon 不持 OSS AK/SK——一律 relay 现铸短 TTL 预签名 URL（httpPutURL/httpGetURL 复用 files.go）。
// 传输进度经 session.file.event 上报（relay 转发给 web 会话临时文件面板，WS-D）。

var (
	// remoteFileSlotInitiateCap —— slot 申请等待上限：relay 本地铸（不路由别的 daemon），秒回；30s 兜底防 hang。
	remoteFileSlotInitiateCap = 30 * time.Second
)

// RemotePutFile 发起「把内容写到目标机 workspace 内某路径」的跨机调用，阻塞等回投响应。
// sessionID 是发起 agent 所在会话（MCP 桥 hello 绑定）——会话作用域 key / 面板事件都挂它。
func (l *RelayLink) RemotePutFile(ctx context.Context, sessionID, target, path string, content []byte) (wire.RemoteFilePutResponse, error) {
	if int64(len(content)) > maxFileBytes {
		return wire.RemoteFilePutResponse{}, fmt.Errorf("内容超过单文件上限 %dMB", maxFileBytes>>20)
	}
	name := filepath.Base(strings.TrimSpace(path))
	// E3：跨机文件也是上行。文本先遮后传（摘要与大小按遮后的字节算）；二进制命中就拒收。
	masked, maskErr := secretUploadBytes(content, "application/octet-stream", name, secretExitUpload)
	if maskErr != nil {
		return wire.RemoteFilePutResponse{}, maskErr
	}
	content = masked
	// ① 会话作用域上传槽（presigned；OSS 未配则诚实失败）。
	slot, err := l.requestFileXferSlot(ctx, sessionID, wire.SessionFileUp, "")
	if err != nil {
		return wire.RemoteFilePutResponse{}, err
	}
	l.emitSessionFileEvent(sessionID, name, wire.SessionFileUp, target, int64(len(content)), wire.SessionFileTransferring)
	// ② 大字节旁路上行（不进 relay WS 帧、不进 PTY）。
	var mode string
	var ossKey string
	if slot.Mode == wire.FileModePresigned && slot.URL != "" {
		if err := l.httpPutURLContext(ctx, slot.URL, "application/octet-stream", content); err != nil {
			l.emitSessionFileEvent(sessionID, name, wire.SessionFileUp, target, int64(len(content)), wire.SessionFileDeleted)
			return wire.RemoteFilePutResponse{}, fmt.Errorf("上传中转失败：%w", err)
		}
		mode, ossKey = wire.FileModePresigned, slot.OssKey
	} else {
		return wire.RemoteFilePutResponse{}, fmt.Errorf("file_transfer_unavailable")
	}

	digest, err := release.SHA256Hex(bytes.NewReader(content))
	if err != nil {
		return wire.RemoteFilePutResponse{}, fmt.Errorf("计算内容摘要失败：%w", err)
	}
	// ③ 小控制帧过 relay 授权门（sameOwner + 四粒度 + park 等审批，与 run_remote_shell 同一套语义）。
	req := wire.RemoteFilePutRequest{
		ReqID:           uuid.NewString(),
		OriginMachineID: l.cfg.MachineID, // relay 以连接登记身份为准，此处自报仅审计留证
		TargetMachineID: target,
		SessionID:       sessionID,
		Path:            path,
		OssKey:          ossKey,
		Size:            int64(len(content)),
		Digest:          digest,
		Mode:            mode,
	}
	f, err := wire.NewFrame(wire.TypeRemoteFilePutRequest, req)
	if err != nil {
		return wire.RemoteFilePutResponse{}, err
	}
	rf, err := l.awaitRemoteResponse(ctx, req.ReqID, f, remoteApprovalBudget+wire.FileTransferTimeout+2*wire.FileTransferReplySlack, string(f.Type))
	if err != nil {
		l.emitSessionFileEvent(sessionID, name, wire.SessionFileUp, target, int64(len(content)), wire.SessionFileDeleted)
		return wire.RemoteFilePutResponse{}, err
	}
	var resp wire.RemoteFilePutResponse
	if err := rf.Decode(&resp); err != nil {
		return wire.RemoteFilePutResponse{}, err
	}
	status := wire.SessionFileDeleted
	if resp.Status == wire.RemoteStatusOK {
		status = wire.SessionFileDone
	}
	l.emitSessionFileEvent(sessionID, name, wire.SessionFileUp, target, int64(len(content)), status, ossKey)
	return resp, nil
}

// RemotePutFileFrom 把**本机工作区内一个已存在文件**的原始字节送到目标机落盘。
// 与 RemotePutFile 的差别只有内容从哪来：这里 daemon 自己开盘读，调用方只给两个路径，文件字节
// 一个都不经过模型输出——这正是二进制与大产物走得通、而 content 那条走不通的原因（JSON 字符串
// 塞不下裸字节，base64 还要凭空多产出三分之一）。本机这一侧的边界与目标机同一把闸。
// 返回 (回投响应, 读到的字节数, error)。
func (l *RelayLink) RemotePutFileFrom(ctx context.Context, sessionID, target, path, sourcePath string) (wire.RemoteFilePutResponse, int64, error) {
	content, err := l.readLocalFileForTransfer(sourcePath)
	if err != nil {
		return wire.RemoteFilePutResponse{}, 0, err
	}
	masked, err := secretUploadBytes(content, "application/octet-stream", filepath.Base(path), secretExitUpload)
	if err != nil {
		return wire.RemoteFilePutResponse{}, 0, err
	}
	resp, err := l.RemotePutFile(ctx, sessionID, target, path, masked)
	if err != nil {
		return resp, 0, err
	}
	return resp, int64(len(masked)), nil
}

// readLocalFileForTransfer 读本机工作区内一个文件的原始字节供跨机传输。路径过 resolveRemoteFilePath
// （与目标机落盘同一把闸：拒 ../ 穿越、拒工作区外绝对路径、拒 symlink 逃逸）；目录 / 不存在 / 超上限
// 一律在**发出任何帧之前**诚实拒——不申请传输槽、不碰 relay。
func (l *RelayLink) readLocalFileForTransfer(sourcePath string) ([]byte, error) {
	abs, err := l.resolveLocalFilePath(sourcePath)
	if err != nil {
		return nil, fmt.Errorf("本机源文件不可用：%w", err)
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return nil, fmt.Errorf("本机源文件不存在：%s", sourcePath)
	}
	if fi.IsDir() {
		return nil, fmt.Errorf("本机源路径是目录，不可传输：%s", sourcePath)
	}
	if fi.Size() > maxFileBytes {
		return nil, fmt.Errorf("本机源文件超过单文件上限 %dMB", maxFileBytes>>20)
	}
	data, err := readLocalTransferBytes(abs)
	if err != nil {
		return nil, fmt.Errorf("读取本机源文件失败：%w", err)
	}
	return data, nil
}

// RemoteReadFile 发起「读回目标机 workspace 内某文件」的跨机调用，阻塞到内容拉回本机（或诚实错误）。
// 返回 (content, resp, err)：resp.Status != ok 时 content 为 nil、err 为 nil（状态映射交 MCP 层）。
func (l *RelayLink) RemoteReadFile(ctx context.Context, sessionID, target, path string) ([]byte, wire.RemoteFileReadResponse, error) {
	req := wire.RemoteFileReadRequest{
		ReqID:           uuid.NewString(),
		OriginMachineID: l.cfg.MachineID,
		TargetMachineID: target,
		SessionID:       sessionID,
		Path:            path,
	}
	f, err := wire.NewFrame(wire.TypeRemoteFileReadRequest, req)
	if err != nil {
		return nil, wire.RemoteFileReadResponse{}, err
	}
	rf, err := l.awaitRemoteResponse(ctx, req.ReqID, f, remoteApprovalBudget+wire.FileTransferTimeout+2*wire.FileTransferReplySlack, string(f.Type))
	if err != nil {
		return nil, wire.RemoteFileReadResponse{}, err
	}
	var resp wire.RemoteFileReadResponse
	if err := rf.Decode(&resp); err != nil {
		return nil, wire.RemoteFileReadResponse{}, err
	}
	if resp.Status != wire.RemoteStatusOK {
		return nil, resp, nil
	}
	name := resp.Name
	if name == "" {
		name = filepath.Base(strings.TrimSpace(path))
	}
	l.emitSessionFileEvent(sessionID, name, wire.SessionFileDown, target, resp.Size, wire.SessionFileTransferring)
	content, err := l.fetchRemoteReadContent(ctx, sessionID, resp)
	if err != nil {
		l.emitSessionFileEvent(sessionID, name, wire.SessionFileDown, target, resp.Size, wire.SessionFileDeleted)
		return nil, resp, err
	}
	// 完整性：目标机随响应带 sha256，下载后必校（不符拒收，红线 G1 不冒充成功）。
	if resp.Digest != "" {
		got, derr := release.SHA256Hex(bytes.NewReader(content))
		if derr != nil || !strings.EqualFold(got, resp.Digest) {
			l.emitSessionFileEvent(sessionID, name, wire.SessionFileDown, target, resp.Size, wire.SessionFileDeleted)
			return nil, resp, fmt.Errorf("完整性校验失败（sha256 不符），拒收内容")
		}
	}
	l.emitSessionFileEvent(sessionID, name, wire.SessionFileDown, target, int64(len(content)), wire.SessionFileDone, resp.OssKey)
	return content, resp, nil
}

// RemoteReadFileTo 读目标机文件并把原始字节落到**本机工作区内**某路径。
// 与 RemoteReadFile 的差别只有内容去哪：不内联回结果，所以大文件与二进制都能完整拿回来
// （内联那条路必须截断，二进制更是只能回一句摘要）。落盘的字节已由 RemoteReadFile 校过 sha256。
// 落点先解析再跨机读：目的地不可用时不白跑一趟，也不会拉回一堆没处放的字节。
// 返回 (回投响应, 落盘绝对路径, 字节数, error)。
func (l *RelayLink) RemoteReadFileTo(ctx context.Context, sessionID, target, path, destPath string) (wire.RemoteFileReadResponse, string, int64, error) {
	abs, err := l.resolveLocalFilePath(destPath)
	if err != nil {
		return wire.RemoteFileReadResponse{}, "", 0, fmt.Errorf("本机落点不可用：%w", err)
	}
	if fi, statErr := os.Stat(abs); statErr == nil && fi.IsDir() {
		return wire.RemoteFileReadResponse{}, "", 0, fmt.Errorf("本机落点是目录，不可写入：%s", destPath)
	}
	content, resp, err := l.RemoteReadFile(ctx, sessionID, target, path)
	if err != nil || resp.Status != wire.RemoteStatusOK {
		return resp, "", 0, err
	}
	if err := atomicWrite(abs, content); err != nil {
		return resp, "", 0, fmt.Errorf("落盘失败：%w", err)
	}
	return resp, abs, int64(len(content)), nil
}

// fetchRemoteReadContent 按目标机回执的模式取回内容：presigned → 经 slot(down) 铸 GET 直连 OSS；
// relay → fetchBlob 取回（dataRef 已 owner 绑定，跨租取回被 relay 拒）。
func (l *RelayLink) fetchRemoteReadContent(ctx context.Context, sessionID string, resp wire.RemoteFileReadResponse) ([]byte, error) {
	if resp.Mode == wire.FileModePresigned && resp.OssKey != "" {
		slot, err := l.requestFileXferSlot(ctx, sessionID, wire.SessionFileDown, resp.OssKey)
		if err != nil {
			return nil, err
		}
		content, err := l.httpGetURLContext(ctx, slot.URL)
		if err != nil {
			return nil, fmt.Errorf("下载中转失败：%w", err)
		}
		if int64(len(content)) > maxFileBytes {
			return nil, fmt.Errorf("内容超过单文件上限 %dMB", maxFileBytes>>20)
		}
		return content, nil
	}
	return nil, fmt.Errorf("file_transfer_unavailable")
}

// requestFileXferSlot 向 relay 申请会话作用域传输槽（up=铸上传 PUT / down=对 ossKey 铸下载 GET）。
// relay 本地应答（不路由别的 daemon），复用 awaitRemoteResponse 的 reqID 关联等待。
func (l *RelayLink) requestFileXferSlot(ctx context.Context, sessionID, direction, ossKey string) (wire.RemoteFileXferSlotResponse, error) {
	req := wire.RemoteFileXferSlotRequest{
		ReqID:     uuid.NewString(),
		SessionID: sessionID,
		MachineID: l.cfg.MachineID,
		Direction: direction,
		OssKey:    ossKey,
	}
	f, err := wire.NewFrame(wire.TypeRemoteFileXferSlotRequest, req)
	if err != nil {
		return wire.RemoteFileXferSlotResponse{}, err
	}
	rf, err := l.awaitRemoteResponse(ctx, req.ReqID, f, remoteFileSlotInitiateCap, string(f.Type))
	if err != nil {
		return wire.RemoteFileXferSlotResponse{}, err
	}
	var resp wire.RemoteFileXferSlotResponse
	if err := rf.Decode(&resp); err != nil {
		return wire.RemoteFileXferSlotResponse{}, err
	}
	if resp.Error != "" {
		return resp, errors.New(resp.Error)
	}
	return resp, nil
}

// emitSessionFileEvent 经 relay 向网页发送会话临时文件面板事件。
// best-effort：未连 relay 时 emit 静默丢弃（面板是辅助观测面，不阻断传输主路）。
// ref 是这件文件在会话临时空间里的中转位（可选，仅传完时给得出来）：网页据它请 relay 铸一个
// 短时效只读地址来预览。给不出来时留空——面板照常显示，只是双击不开预览。
func (l *RelayLink) emitSessionFileEvent(sessionID, name, direction, peer string, size int64, status string, ref ...string) {
	if sessionID == "" {
		return
	}
	ossRef := ""
	if len(ref) > 0 {
		ossRef = ref[0]
	}
	kind, _ := filePreviewKind(name)
	if f, err := wire.NewFrame(wire.TypeSessionFileEvent, wire.SessionFileEvent{
		SessionID: sessionID, Name: name, Direction: direction, Size: size, Status: status, Kind: kind,
		At: time.Now().UTC(), Peer: peer, OssRef: ossRef,
	}); err == nil {
		l.emit(f)
	}
}
