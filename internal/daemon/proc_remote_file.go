package daemon

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/lib/release"
	"github.com/lumenlanai/kite/wire"
)

// proc_remote_file.go —— 跨机文件传输的**执行方**（目标机 daemon-B 侧）。
//
// 本机作为目标机收 relay 授权放行后路由来的请求（镜像 proc_remote_exec.go 的 goroutine 分发）：
//   - remote.file.put.request  → runRemoteFilePut ：从 OSS 预签名 GET拉字节 →
//     沙箱（resolveInWorkspace）→ 上限 + digest 校验 → 原子写。
//   - remote.file.read.request → runRemoteFileRead：沙箱读文件 → 上限校验 → PUT 到 OSS 预签名
//     → 回 ossKey/size/digest。
//
// 沙箱红线（「沙箱不放松」）：路径一律钉进本机默认 workspace（resolveInWorkspace 拒 ../ /
// 越界绝对路径 / symlink 逃逸），**不因「是 agent 发起」放宽**——比 remote_exec 的 workdir（任意已存在
// 目录）更严，文件写入面只开 workspace。凭据红线：本文件不触 OSS AK/SK，只用 relay 铸好的预签名 URL。

// handleRemoteFilePut 执行方处理一条 remote.file.put.request（dispatch 里走 goroutine，不堵读循环）。
func (l *RelayLink) handleRemoteFilePut(req wire.RemoteFilePutRequest) {
	resp := l.runRemoteFilePut(req)
	if f, err := wire.NewFrame(wire.TypeRemoteFilePutResponse, resp); err == nil {
		l.emit(f)
	}
}

// handleRemoteFileRead 执行方处理一条 remote.file.read.request（dispatch 里走 goroutine，不堵读循环）。
func (l *RelayLink) handleRemoteFileRead(req wire.RemoteFileReadRequest) {
	resp := l.runRemoteFileRead(req)
	if f, err := wire.NewFrame(wire.TypeRemoteFileReadResponse, resp); err == nil {
		l.emit(f)
	}
}

// runRemoteFilePut 拉中转字节并沙箱落盘，构造回投响应。
func (l *RelayLink) runRemoteFilePut(req wire.RemoteFilePutRequest) wire.RemoteFilePutResponse {
	resp := wire.RemoteFilePutResponse{
		ReqID:           req.ReqID,
		OriginMachineID: req.OriginMachineID, // relay 已以连接身份权威覆盖，原样回带
		TargetMachineID: l.cfg.MachineID,
		Path:            req.Path,
		Status:          wire.RemoteStatusError,
	}
	abs, err := l.resolveRemoteFilePath(req.Path, req.WorkspacePolicy)
	if err != nil {
		resp.Error = err.Error()
		return resp
	}
	if fi, statErr := os.Stat(abs); statErr == nil && fi.IsDir() {
		resp.Error = "目标是目录，不可写入"
		return resp
	}
	data, err := l.fetchFileBytes(req.Mode, req.GetURL, req.OssKey)
	if err != nil {
		resp.Error = "拉取中转字节失败：" + err.Error()
		return resp
	}
	if int64(len(data)) > maxFileBytes {
		resp.Error = fmt.Sprintf("文件超过上限（%dMB）", maxFileBytes>>20)
		return resp
	}
	// 到达即校 sha256（与 handleFilePut 同口径）：发起 daemon 总带 digest，不符拒落盘。
	// 空 digest = 异常/旧发起端 → 跳过校验（向后兼容口径，非「校验通过」）。
	if req.Digest != "" {
		got, derr := release.SHA256Hex(bytes.NewReader(data))
		if derr != nil || !strings.EqualFold(got, req.Digest) {
			resp.Error = "完整性校验失败（sha256 不符），拒绝落盘"
			l.log.Warn("跨机写文件完整性校验失败，拒落盘", zap.String("path", req.Path),
				zap.String("origin", req.OriginMachineID), zap.String("want", req.Digest), zap.String("got", got))
			return resp
		}
	}
	if err := atomicWrite(abs, data); err != nil {
		resp.Error = "写盘失败：" + err.Error()
		return resp
	}
	resp.Status = wire.RemoteStatusOK
	l.log.Info("跨机 remote_file_put 落盘", zap.String("origin", req.OriginMachineID),
		zap.String("reqId", req.ReqID), zap.String("path", abs), zap.Int("bytes", len(data)))
	// 面板事件：文件下行落到本机。
	l.emitSessionFileEvent(req.SessionID, filepath.Base(abs), wire.SessionFileDown, req.OriginMachineID, int64(len(data)), wire.SessionFileDone)
	return resp
}

// runRemoteFileRead 沙箱读文件并上传到中转位，构造回投响应。
func (l *RelayLink) runRemoteFileRead(req wire.RemoteFileReadRequest) wire.RemoteFileReadResponse {
	resp := wire.RemoteFileReadResponse{
		ReqID:           req.ReqID,
		OriginMachineID: req.OriginMachineID,
		TargetMachineID: l.cfg.MachineID,
		Status:          wire.RemoteStatusError,
	}
	abs, err := l.resolveRemoteFilePath(req.Path, req.WorkspacePolicy)
	if err != nil {
		resp.Error = err.Error()
		return resp
	}
	fi, err := os.Stat(abs)
	if err != nil {
		resp.Error = "文件不存在"
		return resp
	}
	if fi.IsDir() {
		resp.Error = "目标是目录，不支持读取"
		return resp
	}
	if fi.Size() > maxFileBytes {
		resp.Error = fmt.Sprintf("文件超过上限（%dMB）", maxFileBytes>>20)
		return resp
	}
	data, err := readLocalTransferBytes(abs)
	if err != nil {
		resp.Error = "读取失败：" + err.Error()
		return resp
	}
	// E3：跨机文件上行——文本先遮后传（摘要与大小按遮后的字节算），二进制命中就拒收。
	masked, maskErr := secretUploadBytes(data, "application/octet-stream", filepath.Base(abs), secretExitUpload)
	if maskErr != nil {
		resp.Error = maskErr.Error()
		return resp
	}
	data = masked
	digest, err := release.SHA256Hex(bytes.NewReader(data))
	if err != nil {
		resp.Error = "计算摘要失败：" + err.Error()
		return resp
	}
	// 字节上行中转位：presigned（relay 铸好的会话作用域 PUT），不可回退 relay blob。
	if req.Mode == wire.FileModePresigned && req.PutURL != "" {
		if err := l.httpPutURL(req.PutURL, "application/octet-stream", data); err != nil {
			resp.Error = "上传中转失败：" + err.Error()
			return resp
		}
		resp.Mode = wire.FileModePresigned
		resp.OssKey = req.OssKey
	} else {
		resp.Error = "file_transfer_unavailable"
		return resp
	}

	resp.Status = wire.RemoteStatusOK
	resp.Name = filepath.Base(abs)
	resp.Size = int64(len(data))
	resp.Digest = digest
	l.log.Info("跨机 remote_file_read 就绪", zap.String("origin", req.OriginMachineID),
		zap.String("reqId", req.ReqID), zap.String("path", abs), zap.Int("bytes", len(data)), zap.String("mode", resp.Mode))
	// 面板事件：文件从本机上行进会话空间。
	l.emitSessionFileEvent(req.SessionID, resp.Name, wire.SessionFileUp, req.OriginMachineID, resp.Size, wire.SessionFileDone, resp.OssKey)
	return resp
}

// resolveRemoteFilePath 执行方用：把收到的跨机传输 path 钉进本机默认 workspace 沙箱。
// 错误文案以「目标机」口吻写——它会被回投给发起方，那一侧看到的正是目标机的边界。
func (l *RelayLink) resolveRemoteFilePath(p string, policies ...*wire.WorkspacePolicy) (string, error) {
	return l.resolveWorkspaceFilePath(p, "目标机", policies...)
}

// resolveLocalFilePath 发起方用：source_path / dest_path 走的是**发起机自己**的工作区，
// 与目标机同一把闸、同一套判定，只有文案口吻不同——发起侧撞界时收到「目标机工作区越界」会指错地方。
// 不带 relay policy：本机路径是这台机器自己的事，policy 是 relay 给下行命令划的范围。
func (l *RelayLink) resolveLocalFilePath(p string) (string, error) {
	return l.resolveWorkspaceFilePath(p, "本机")
}

// resolveWorkspaceFilePath 是上面两者共用的那一把闸（判定只写一处）：
//   - 相对路径：直接过 resolveInWorkspace（拒 ../ 穿越 / symlink 逃逸，files.go 同一把闸）；
//   - 绝对路径：仅当落在默认 workspace 内时折算成相对再过沙箱，越界诚实拒（agent 常给绝对路径，
//     窄放行「工作区内绝对路径」提高可用性、不放宽边界）。
func (l *RelayLink) resolveWorkspaceFilePath(p, side string, policies ...*wire.WorkspacePolicy) (string, error) {
	var policy *wire.WorkspacePolicy
	if len(policies) > 0 {
		policy = policies[0]
	}
	root, err := canonicalWorkspaceForCommand(l.cfg.Workspace, policy)
	if err != nil {
		return "", fmt.Errorf("%s默认工作区不可用：%w", side, err)
	}
	rel := strings.TrimSpace(p)
	if rel == "" {
		return "", fmt.Errorf("路径为空")
	}
	if filepath.IsAbs(rel) {
		resolved, resolveErr := resolveLongestExisting(filepath.Clean(rel))
		if resolveErr != nil || !canonicalPathContained(root, resolved) {
			return "", fmt.Errorf("路径越界：仅允许%s默认工作区（%s）内的路径", side, root)
		}
		r, err := filepath.Rel(root, resolved)
		if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(os.PathSeparator)) {
			return "", fmt.Errorf("路径越界：仅允许%s默认工作区（%s）内的路径", side, root)
		}
		rel = r
	}
	return resolveInWorkspace(root, rel)
}
