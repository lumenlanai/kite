package relay

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/lib/archivestore"
	"github.com/lumenlanai/kite/wire"
)

// 远程文件中转控制面：relay 只做 ① owner+scope+size+限频校验 ② 铸短 TTL 预签名 URL
// ③ 路由控制帧。文件字节走 web↔OSS / daemon↔OSS 直连（OSS 未配则明确失败）。
// 文件内容不再通过 relay blob 或内联帧中转。

type teamFileAudience = ext.TeamFileAudience

// maxFileXferBytes 单文件中转上限：与 daemon、网页同读 wire.MaxAttachmentBytes 这一处（50MB）。
const maxFileXferBytes = wire.MaxAttachmentBytes

var presignedArchiveBackends = [...]string{"oss", "s3"}

// fileXferMode 仅允许支持预签名的后端，缺失或签名失败均不可回退。
func (a *App) fileXferMode() string {
	if a.archiveStore != nil && (slices.Contains(presignedArchiveBackends[:], a.archiveStore.Backend()) ||
		(a.hasTeamPolicy() && a.teamPolicy().TeamFileXferAvailable())) {
		return wire.FileModePresigned
	}
	return ""
}

// fileXferFailure 说明这一趟为什么拿不到中转位：站点没有能用的文件存储（重试没用），还是这一次没办成（可以重试）。
// 配了存储但启动时没连上的算后者。
func (a *App) fileXferFailure() string {
	if a.fileXferMode() != wire.FileModePresigned && !a.archiveOpenFailed {
		return wire.FileErrorStorageNotConfigured
	}
	return "file_transfer_unavailable"
}

func (a *App) fileXferPutURL(ctx context.Context, key, contentType string, audience teamFileAudience, cacheTagging bool) (string, error) {
	if a.hasTeamPolicy() {
		return a.teamPolicy().TeamFileXferURL(http.MethodPut, key, contentType, audience)
	}
	return a.archiveStore.SignPut(ctx, key, contentType, cacheTagging)
}

func (a *App) fileXferGetURL(ctx context.Context, key string, audience teamFileAudience) (string, error) {
	if a.hasTeamPolicy() {
		return a.teamPolicy().TeamFileXferURL(http.MethodGet, key, "", audience)
	}
	return a.archiveStore.URL(ctx, key)
}

// fileXferKey 拼中转暂存件 Key（强制走 KeyBuilder，禁裸拼）：kite/u/{userId}/filexfer/{nonce}。
// 新中转位先记持久清理队列：完成后一小时到期；旧对象仍依赖部署侧 lifecycle。
func fileXferKey(userID, nonce string) string {
	return archivestore.UserKey(userID, "filexfer", nonce)
}

// newFileNonce 生成中转暂存件随机 nonce（16 字节 hex）。
func newFileNonce() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// fileGuardPolicy returns the exact effective roots together with the authorization decision.
// Every caller that routes a filesystem action to daemon must put this policy on that command.
func (a *App) fileGuardPolicy(actor, machineID, root, op string) (*wire.WorkspacePolicy, string) {
	// 形状闸（沙箱外输入校验，防注入 / 控制符 / 超长）：machineID 字符集 + root 长度/控制符。
	// 语义沙箱（../ / 绝对 / symlink）在 daemon resolveInWorkspace；这里只挡明显畸形输入，不过即诚实回错。
	if !validMachineID(machineID) || !validRelPath(root) {
		a.log.Warn("relay: 文件操作输入畸形被拒（E10 形状校验）",
			zap.String("machine", machineID), zap.String("op", op))
		return nil, "bad_path"
	}
	if !a.ownsMachine(actor, machineID) {
		a.denyCrossTenant(actor, machineID, "", op)
		return nil, "not_authorized"
	}
	// 演示凭证文件面只读（R6，demo.go）：树/读/取产物放行，写/删/改拒——共享演示机不可被涂改。
	if !demoFileOpAllowed(op) && a.denyDemoWS(actor, machineID, "", op) {
		return nil, "not_authorized"
	}
	if !a.hub.DaemonOnline(machineID) {
		return nil, "machine_unavailable"
	}
	// 取 scope 必走 effectiveScope 单一收口（owner→token.Scope；grantee→grant∩token）。
	// 绝不直读 a.authn.ScopeOf——否则 grantee 用 owner 完整 scope 越 grant 目录读写文件（CI 红线守护）。
	scope, scopeOK, scopeErr := a.effectiveScope(actor, machineID)
	if scopeErr != nil || !scopeOK {
		a.log.Warn("relay: 文件操作 scope 暂不可用或凭证已失效，fail-close",
			zap.String("machine", machineID), zap.String("root", root), zap.String("op", op), zap.Error(scopeErr))
		if scopeErr != nil {
			return nil, "machine_unavailable"
		}
		return nil, "not_authorized"
	}
	if len(scope.Workspaces) > 0 && !scope.AllowsWorkspace(root) {
		a.log.Warn("relay: 文件操作被 scope 拒绝",
			zap.String("machine", machineID), zap.String("root", root), zap.String("op", op))
		return nil, "not_authorized"
	}
	policy, valid := workspacePolicyFromScope(scope)
	if !valid {
		a.log.Warn("relay: 文件操作 effective workspace policy 非法，fail-close",
			zap.String("machine", machineID), zap.String("op", op))
		return policy, "not_authorized"
	}
	if !a.daemonCanEnforceWorkspacePolicy(machineID, policy) {
		a.log.Warn("relay: 目标 daemon 不支持受限 canonical workspace jail，fail-close",
			zap.String("machine", machineID), zap.String("op", op))
		return policy, "not_authorized"
	}
	return policy, ""
}

func validFolderRequestID(id string) bool {
	return id != "" && utf8.RuneCountInString(id) <= 128
}

// enqueueFolderFailure answers only the requesting connection. The page words
// the failure from ErrorCode; Error carries the same code for older pages.
func enqueueFolderFailure(origin *wsConn, kind wire.Type, id, machine, path, relative, code string) {
	var response any
	if kind == wire.TypeDirListResponse {
		response = wire.DirListResponse{ReqID: id, MachineID: machine, Path: path, Error: code, ErrorCode: code}
	} else {
		response = wire.FileTreeResponse{ReqID: id, MachineID: machine, Root: path, RelPath: relative, Error: code, ErrorCode: code}
	}
	if frame, err := wire.NewFrame(kind, response); err == nil {
		origin.enqueue(frame)
	}
}

func (a *App) rejectWebRead(origin *wsConn, f wire.Frame) {
	if origin == nil {
		return
	}
	switch f.Type {
	case wire.TypeConvSnapshotRequest:
		var cmd wire.ConvSnapshotRequest
		if f.Decode(&cmd) == nil && cmd.RequestID != "" && len(cmd.RequestID) <= 128 {
			a.denyConversationSnapshot("", origin, cmd, wire.ConvSnapshotDeniedSessionGone)
		}
	case wire.TypeDirListRequest:
		var cmd wire.DirListRequest
		if f.Decode(&cmd) == nil && validFolderRequestID(cmd.ReqID) {
			enqueueFolderFailure(origin, wire.TypeDirListResponse, cmd.ReqID, cmd.MachineID, cmd.Path, "", "not_authorized")
		}
	case wire.TypeFileTreeRequest:
		var cmd wire.FileTreeRequest
		if f.Decode(&cmd) == nil && validFolderRequestID(cmd.ReqID) {
			enqueueFolderFailure(origin, wire.TypeFileTreeResponse, cmd.ReqID, cmd.MachineID, cmd.Root, cmd.RelPath, "not_authorized")
		}
	}
}

// fileRateOK 复用 blob 字节滑动窗口对 actor 限频：超额返回 false。
func (a *App) fileRateOK(actor string, n int64) bool {
	if a.blobByteWindow == nil {
		return true
	}
	ok, _ := a.blobByteWindow.add(actor, n)
	return ok
}

// 原 BUG#2 MEDIUM 缺口（无绝对路径的文件**内容**响应被机器级 broadcastToOwner 广播
// 泄露给收窄 grantee）已由 deliverFileResponse 的「reqId→发起连接定向投递」修复——文件内容响应（FileRead/Get/
// Put/Op/Write）一律走 deliverFileResponse、不再机器级广播。带绝对路径的浏览帧（FileTreeResponse.Root /
// DirListResponse.Path）走 broadcastFilePathScoped / filePathVisibleTo 收窄。

// deliverFileResponse 把文件**内容**响应只定向回发起的 web 连接：
//   - 据 reqId 取发起来源（连接 + 发起 Root + actor）；未登记（连接已断 / relay 重启 / 内部调用）→ 诚实丢弃，
//     **绝不回退机器级广播**（那正是把 owner scope 外内容泄露给收窄 grantee 的口子）。
//   - effectiveScope 复核：发起连接此刻仍须对该机 + 发起 Root 有可见性（撤分享 / 到期竞态 → fail-closed 丢弃）。
//     owner / dev / 无主 / 整机分享经 filePathVisibleTo 内的 machineOwnerExempt + 空 scope 放行 = 零回归。
//   - 只发该连接（hub.sendToWebConn 校连接仍在册），同租其它 tab / 收窄 grantee 都收不到他人请求的文件内容。
//   - terminal=true：该 reqId 生命周期到此结束（read/get/op/write result），投递即 consume 删登记
//     回收内存；put.init.response 后还有 put.commit→put.result，故 terminal=false（不删、保留供后续响应定向）。
func (a *App) deliverFileResponse(machineID, reqID string, t wire.Type, payload any, terminal bool) {
	if candidate, found := a.fileReqs.get(reqID); found && candidate.machineID != machineID {
		return
	}
	origin, ok := a.fileOrigin(reqID, terminal)
	if !ok {
		return // 发起方已不在（断连 / 重启 / 未登记）→ 丢弃，绝不广播
	}
	// dev 逃生身份（actor==""/"web"）走 filePathVisibleTo 的 ownsMachine→machineOwnerExempt 放行；
	// 收窄 grantee 的 root 越界在此 fail-closed。
	if !a.filePathVisibleTo(origin.actor, machineID, origin.root) {
		return
	}
	ef, err := wire.NewFrame(t, payload)
	if err != nil {
		return
	}
	if origin.external != nil {
		origin.external(ef)
	} else {
		a.hub.sendToWebConn(origin.conn, ef)
	}
}

// deliverFileError 把 **shape-only** 的错误 / 拒绝响应（仅 Status+Error，无文件内容）定向回发起连接：
// **无论 path scope 都投递**——让越 scope / 离线 / 限频被拒的发起方**即时拿到错误**，不挂到 web 30s pending 超时
// （红线 G1：诚实回错）。不做 effectiveScope 复核（无内容可泄露，"无权限/离线"消息不暴露 scope 外文件存在性）；仍只发
// 发起连接（不广播）。错误 = 终态，投递即 consume 删登记（[LOW-1①]）。
func (a *App) deliverFileError(_, reqID string, t wire.Type, payload any) {
	origin, ok := a.fileReqs.consume(reqID)
	if !ok {
		return
	}
	ef, err := wire.NewFrame(t, payload)
	if err != nil {
		return
	}
	if origin.external != nil {
		origin.external(ef)
	} else {
		a.hub.sendToWebConn(origin.conn, ef)
	}
}

// fileOrigin 取发起来源：terminal 时 consume（取并删，回收内存 [LOW-1①]），否则 get（保留供后续响应定向）。
func (a *App) fileOrigin(reqID string, terminal bool) (fileReqOrigin, bool) {
	if terminal {
		return a.fileReqs.consume(reqID)
	}
	return a.fileReqs.get(reqID)
}

// broadcastFilePathScoped 同 broadcastToOwner，但对 grantee 追加 workspace scope（path = 响应对应的绝对
// 工作区路径）。仅用于响应侧带可判定绝对路径的浏览帧（FileTreeResponse.Root /
// DirListResponse 经 app.go 同款谓词）。空 scope（整机分享）放行 = 零回归，与 sessionAccessibleTo 同口径。
func (a *App) broadcastFilePathScoped(machineID, path string, t wire.Type, payload any) {
	ef, err := wire.NewFrame(t, payload)
	if err != nil {
		return
	}
	a.hub.BroadcastFiltered(ef, func(actor string) bool {
		return a.filePathVisibleTo(actor, machineID, path)
	})
}

// ── web → relay 下行控制帧 ──

// onFilePutInit 上传第一步：校验后铸预签名 PUT，回 web。relay 本地处理、不下行 daemon。
func (a *App) onFilePutInit(actor string, cmd wire.FilePutInit) {
	resp := wire.FilePutInitResponse{ReqID: cmd.ReqID}
	if _, code := a.fileGuardPolicy(actor, cmd.MachineID, cmd.Root, "file.put"); code != "" {
		resp.Error = "无权限或机器离线"
		a.deliverFileError(cmd.MachineID, cmd.ReqID, wire.TypeFilePutInitResponse, resp)
		return
	}
	if cmd.Size < 0 || cmd.Size > maxFileXferBytes {
		resp.Error = fmt.Sprintf("文件超过上限（%dMB）", maxFileXferBytes>>20)
		a.deliverFileError(cmd.MachineID, cmd.ReqID, wire.TypeFilePutInitResponse, resp)
		return
	}
	if !a.fileRateOK(actor, cmd.Size) {
		resp.Error = "上传过于频繁，请稍后再试"
		a.deliverFileError(cmd.MachineID, cmd.ReqID, wire.TypeFilePutInitResponse, resp)
		return
	}
	// OSS web 文件抽屉上传计入**机器 owner**（谁的机器谁付，与 PTY / 跨机口径一致；bytes 走
	// web↔OSS 直连不过 relay，无 session 维度）。owner 空（无主）由 recordOSSTraffic 守门。
	owner, _, ownerErr := lookupMachineOwner(a.authn, cmd.MachineID)
	if ownerErr != nil {
		resp.Error = "机器归属校验暂不可用，请稍后重试"
		a.deliverFileError(cmd.MachineID, cmd.ReqID, wire.TypeFilePutInitResponse, resp)
		return
	}
	if nonce, small := a.mintSmallAttachment(actor, cmd); small {
		resp.Mode, resp.Ref = wire.FileModeRelay, nonce
		a.deliverFileResponse(cmd.MachineID, cmd.ReqID, wire.TypeFilePutInitResponse, resp, false)
		return
	}
	resp.Mode, resp.Ref, resp.PutURL = a.mintFileReadXferSlot(actor, fileXferDefaultContentType, "", cmd.CacheTagging, ext.TeamFileBrowser)
	if resp.Mode != wire.FileModePresigned {
		resp.Error = a.fileXferFailure()
		a.deliverFileError(cmd.MachineID, cmd.ReqID, wire.TypeFilePutInitResponse, resp)
		return
	}

	if owner != "" {
		a.recordOSSTraffic(owner, cmd.Size)
	}

	// init 响应非终态（后随 put.commit→put.result 用同 reqId 定向），terminal=false 不删登记。
	a.deliverFileResponse(cmd.MachineID, cmd.ReqID, wire.TypeFilePutInitResponse, resp, false)
}

// onFilePutCommit 上传第二步：为 daemon 铸预签名 GET（presigned 模式）+ 审计 + 路由到 daemon。
func (a *App) onFilePutCommit(actor string, cmd wire.FilePutCommit) {
	policy, code := a.fileGuardPolicy(actor, cmd.MachineID, cmd.Root, "file.put")
	if code != "" {
		// 上传中途撤权 / 离线：诚实回错给发起连接（shape-only），不静默挂死其 pending（红线 G1）。
		a.deliverFileError(cmd.MachineID, cmd.ReqID, wire.TypeFilePutResult, wire.FilePutResult{
			ReqID: cmd.ReqID, RelPath: cmd.RelPath, Status: wire.FileStatusError, Error: "无权限或机器离线",
		})
		return
	}
	if cmd.Mode == wire.FileModeRelay {
		data, valid := a.consumeSmallAttachment(actor, cmd)
		if !valid {
			a.deliverFileError(cmd.MachineID, cmd.ReqID, wire.TypeFilePutResult, wire.FilePutResult{ReqID: cmd.ReqID, Status: wire.FileStatusError, Error: "file_transfer_expired"})
			return
		}
		cmd.GetURL = "" // Never forward a caller URL to a daemon.
		cmd.WorkspacePolicy = policy
		a.audit.Log(AuditEntry{Kind: AuditFilePut, MachineID: cmd.MachineID, Actor: actor, Detail: putAuditDetail(cmd.RelPath, cmd.Digest)})
		frame, err := wire.NewFrame(wire.TypeFilePutCommit, cmd)
		if err != nil || !a.routeToDaemon(cmd.MachineID, frame) {
			a.deliverFileError(cmd.MachineID, cmd.ReqID, wire.TypeFilePutResult, wire.FilePutResult{ReqID: cmd.ReqID, Status: wire.FileStatusError, Error: "file_transfer_unavailable"})
			return
		}
		if a.traffic != nil {
			a.traffic.AddDown(cmd.AttachmentSessionID, cmd.MachineID, len(data))
		}
		return
	}
	if cmd.ContentB64 != "" || cmd.Mode != wire.FileModePresigned || a.fileXferMode() != wire.FileModePresigned {
		a.deliverFileError(cmd.MachineID, cmd.ReqID, wire.TypeFilePutResult, wire.FilePutResult{ReqID: cmd.ReqID, Status: wire.FileStatusError, Error: "file_transfer_unavailable"})
		return
	}

	cmd.WorkspacePolicy = policy
	if cmd.Mode == wire.FileModePresigned {
		key := fileXferKey(archiveUserID(actor), cmd.Ref)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := a.completeFileTransfer(ctx, key, cmd.Ref)
		var url string
		if err == nil {
			url, err = a.fileXferGetURL(ctx, key, ext.TeamFileWorkspace)
		}
		if err != nil || url == "" {
			a.log.Warn("relay: 铸预签名 GET 失败", zap.Error(err))
			a.deliverFileError(cmd.MachineID, cmd.ReqID, wire.TypeFilePutResult, wire.FilePutResult{
				ReqID: cmd.ReqID, RelPath: cmd.RelPath, Status: wire.FileStatusError, Error: "中转暂存件不可达",
			})
			return
		}
		cmd.GetURL = url
	}
	// digest 完整性证据随 commit 透传到 daemon（FilePutCommit.Digest 由 web 算，struct round-trip
	// 自动保留）；审计 detail 追加 sha256 前 12 位作完整性留证（接 E12）。
	a.audit.Log(AuditEntry{Kind: AuditFilePut, MachineID: cmd.MachineID, Actor: actor, Detail: putAuditDetail(cmd.RelPath, cmd.Digest)})
	if f, err := wire.NewFrame(wire.TypeFilePutCommit, cmd); err == nil {
		a.routeToDaemon(cmd.MachineID, f)
	}
}

// onFileGetRequest 下载：为 daemon 铸预签名 PUT（presigned 模式）+ 审计 + 路由到 daemon。
func (a *App) onFileGetRequest(actor string, cmd wire.FileGetRequest) {
	policy, code := a.fileGuardPolicy(actor, cmd.MachineID, cmd.Root, "file.get")
	if code != "" {
		// shape-only 拒绝无条件回发起连接（不过 scope 复核），避免 web 挂死到超时（红线 G1）。
		a.deliverFileError(cmd.MachineID, cmd.ReqID, wire.TypeFileGetResponse, wire.FileGetResponse{
			ReqID: cmd.ReqID, Status: wire.FileStatusError, Error: "无权限或机器离线",
		})
		return
	}
	cmd.WorkspacePolicy = policy
	owner, _, ownerErr := lookupMachineOwner(a.authn, cmd.MachineID)
	if ownerErr != nil {
		a.deliverFileError(cmd.MachineID, cmd.ReqID, wire.TypeFileGetResponse, wire.FileGetResponse{
			ReqID: cmd.ReqID, Status: wire.FileStatusError, Error: "机器归属校验暂不可用，请稍后重试",
		})
		return
	}
	a.fileReqs.bindOwner(cmd.ReqID, cmd.MachineID, owner)
	cmd.CacheScope = fileDownloadScope(actor, owner, cmd.MachineID)
	cmd.Mode, cmd.Ref, cmd.PutURL = a.mintFileReadXferSlot(actor, fileXferDefaultContentType, cmd.CacheScope, a.hub.DaemonSupportsCachePutTagging(cmd.MachineID), ext.TeamFileWorkspace)
	if cmd.Mode != wire.FileModePresigned {
		a.deliverFileError(cmd.MachineID, cmd.ReqID, wire.TypeFileGetResponse, wire.FileGetResponse{ReqID: cmd.ReqID, Status: wire.FileStatusError, Error: a.fileXferFailure()})
		return
	}
	cmd.CacheTTLSeconds = int(fileDownloadCacheTTL / time.Second)
	a.fileReqs.bindTransfer(cmd.ReqID, cmd.MachineID, cmd.Ref, cmd.CacheScope)

	a.audit.Log(AuditEntry{Kind: AuditFileGet, MachineID: cmd.MachineID, Actor: actor, Detail: textx.TruncForAudit(cmd.RelPath)})
	if f, err := wire.NewFrame(wire.TypeFileGetRequest, cmd); err == nil {
		a.routeToDaemon(cmd.MachineID, f)
	}
}

// onFileOpRequest 整理（mkdir/delete/rename/move）：审计 + 路由到 daemon。
func (a *App) onFileOpRequest(actor string, cmd wire.FileOpRequest) {
	policy, code := a.fileGuardPolicy(actor, cmd.MachineID, cmd.Root, "file."+cmd.Op)
	if code != "" {
		// shape-only 拒绝无条件回发起连接（不过 scope 复核），避免 web 挂死到超时（红线 G1）。
		a.deliverFileError(cmd.MachineID, cmd.ReqID, wire.TypeFileOpResult, wire.FileOpResult{
			ReqID: cmd.ReqID, Op: cmd.Op, Status: wire.FileStatusError, Error: "无权限或机器离线",
		})
		return
	}
	cmd.WorkspacePolicy = policy
	detail := cmd.RelPath
	if cmd.DestPath != "" {
		detail += " → " + cmd.DestPath
	}
	a.audit.Log(AuditEntry{Kind: fileOpAuditKind(cmd.Op), MachineID: cmd.MachineID, Actor: actor, Detail: textx.TruncForAudit(detail)})
	if f, err := wire.NewFrame(wire.TypeFileOpRequest, cmd); err == nil {
		a.routeToDaemon(cmd.MachineID, f)
	}
}

// onFileReadRequest 在线预览：owner+scope 守门 + 审计 + 预铸富预览旁路中转位 + 路由到 daemon
// （沙箱在 daemon 侧， +）。
func (a *App) onFileReadRequest(actor string, cmd wire.FileReadRequest, auditCommand ...string) {
	if cmd.SessionID != "" {
		s, ok := a.sessions.Get(cmd.SessionID)
		if !ok || s.MachineID != cmd.MachineID || s.Workspace != cmd.Root || !a.sessionAccessibleTo(actor, cmd.SessionID) {
			a.deliverFileError(cmd.MachineID, cmd.ReqID, wire.TypeFileReadResponse, wire.FileReadResponse{ReqID: cmd.ReqID, Status: wire.FileStatusError, Error: wire.FileReadErrorFailed})
			return
		}
	}
	policy, code := a.fileGuardPolicy(actor, cmd.MachineID, cmd.Root, "file.read")
	if code != "" {
		// 守门不过（非 owner / 离线 / scope 外）：经 deliverFileError 把 shape-only 错误**无条件**回发起连接——
		// 不再过 effectiveScope 复核（否则越 scope 的 grantee 拒绝响应被复核吞掉、其 30s pending
		// 挂死；错误无内容、不泄露 scope 外文件存在性）。红线 G1：诚实回错。
		a.deliverFileError(cmd.MachineID, cmd.ReqID, wire.TypeFileReadResponse, wire.FileReadResponse{
			ReqID: cmd.ReqID, Status: wire.FileStatusError, Error: wire.FileReadErrorMachineUnavailable,
		})
		return
	}
	cmd.WorkspacePolicy = policy
	limit := int64(wire.MaxAttachmentBytes)
	if wire.IsMediaPreviewKind(fileReadPreviewKind(cmd.RelPath)) || cmd.SessionID != "" {
		limit = wire.MaxMediaPreviewBytes
	}
	if cmd.RawMaxBytes > int64(wire.MaxAttachmentBytes) {
		cmd.RawMaxBytes = int64(wire.MaxAttachmentBytes)
	}
	if cmd.RawMaxBytes > 0 && cmd.RawMaxBytes <= limit {
		limit = cmd.RawMaxBytes
	}
	if cmd.MaxBytes <= 0 || cmd.MaxBytes > limit {
		cmd.MaxBytes = limit
	}
	// 预铸富预览旁路中转位（仅 presigned PUT）：daemon 按实际 size+MIME 决定是否
	// 用得上——本地签名成本可忽略、未用上的 OSS 暂存位挂 24h lifecycle 自动过期，不用不留痕。
	//
	// 媒体（video/audio）按后缀铸**真实 MIME** 的位：网页要把这个地址直接交给 <video> 边下边播，
	// 对象自身得带 video/mp4 这类头才起得来（octet-stream 在 Safari/Firefox 上一律黑屏）。预签名把
	// Content-Type 计进签名串，所以铸什么就得连同 PutContentType 一起下发、daemon 原样用。
	// 后缀判定走 wire 的共享表（单一来源），relay 这边只按名字猜——真实类型仍由 daemon 定，猜错了
	// 无非是位没用上、24h 自动过期。
	putCT := fileXferDefaultContentType
	if kind, mime := wire.MediaPreviewMIME(cmd.RelPath); kind != "" {
		putCT = mime
	}
	// 复用范围只由 relay 签发，网页带来的一律丢弃。归属一时查不到只影响复用、不影响预览本身：这一趟照常整份上传。
	cmd.CacheScope, cmd.CacheTTLSeconds = "", 0
	scope := ""
	if a.fileXferMode() == wire.FileModePresigned {
		if owner, _, err := lookupMachineOwner(a.authn, cmd.MachineID); err != nil {
			a.log.Warn("relay: 预览复用范围暂不可签发，本次不复用", zap.String("machine", cmd.MachineID), zap.Error(err))
		} else if a.fileReqs.bindOwner(cmd.ReqID, cmd.MachineID, owner) {
			scope = filePreviewScope(actor, owner, cmd.MachineID, putCT)
		}
	}
	cmd.Mode, cmd.Ref, cmd.PutURL = a.mintFileReadXferSlot(actor, putCT, scope, a.hub.DaemonSupportsCachePutTagging(cmd.MachineID), ext.TeamFileWorkspace)
	if cmd.Mode != wire.FileModePresigned {
		a.deliverFileError(cmd.MachineID, cmd.ReqID, wire.TypeFileReadResponse, wire.FileReadResponse{ReqID: cmd.ReqID, Status: wire.FileStatusError, Error: a.fileXferFailure()})
		return
	}

	if cmd.Mode == wire.FileModePresigned {
		cmd.PutContentType = putCT
		if scope != "" {
			cmd.CacheScope = scope
			cmd.CacheTTLSeconds = int(filePreviewReuseTTL / time.Second)
		}
		// 预铸的位总要记下：签了范围的据此判「交回的是不是上次那份」，没签的据此只认它自己这个位。
		a.fileReqs.bindTransfer(cmd.ReqID, cmd.MachineID, cmd.Ref, scope)
	}
	detail := cmd.RelPath
	if len(auditCommand) == 1 {
		detail = auditCommand[0]
	}
	a.audit.Log(AuditEntry{Kind: AuditFileRead, MachineID: cmd.MachineID, Actor: actor, Detail: textx.TruncForAudit(detail)})
	if f, err := wire.NewFrame(wire.TypeFileReadRequest, cmd); err == nil {
		a.routeToDaemon(cmd.MachineID, f)
	}
}

// fileXferDefaultContentType 旁路中转位的默认 Content-Type（既有 image/pdf/html 与下载路径的口径，
// 它们把字节整份取回网页再自行按 MimeType 渲染，对象头是什么无所谓）。媒体另按真实 MIME 铸，见上。
const fileXferDefaultContentType = ext.FileXferDefaultContentType

// mintFileReadXferSlot 为 file.read 预铸旁路中转位（镜像 onFileGetRequest 铸法，抽成独立函数
// 而非直接改动 onFileGetRequest——避免牵动已稳定验证过的下载路径）。presigned 模式铸一次性 PUT 位；
// 上传、预览、下载与附件复用该签发入口；OSS 不可用则失败。
// contentType 是签名所用的类型，daemon 上传时必须一字不差地回填（见 wire.FileReadRequest.PutContentType）。
// scope 是这一趟签发的复用范围（空 = 不复用），随中转位登记进清理队列，响应回来据此核对。
func (a *App) mintFileReadXferSlot(actor, contentType, scope string, cacheTagging bool, audience teamFileAudience) (mode, ref, putURL string) {
	if a.fileXferMode() != wire.FileModePresigned {
		return "", "", ""
	}
	if contentType == "" {
		contentType = fileXferDefaultContentType
	}
	nonce := newFileNonce()
	key := fileXferKey(archiveUserID(actor), nonce)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	url, err := a.signTrackedFilePut(ctx, key, nonce, scope, contentType, cacheTagging, audience)
	if err != nil || url == "" {
		a.log.Warn("relay: 预览旁路铸预签名 PUT 失败，不启用 relay 中转", zap.Error(err))
		return "", "", ""
	}
	return wire.FileModePresigned, nonce, url
}

// onFileWriteRequest 在线编辑保存：owner+scope 守门 + 审计 + 路由到 daemon（沙箱 + 原子写在 daemon 侧）。
func (a *App) onFileWriteRequest(actor string, cmd wire.FileWriteRequest) {
	policy, code := a.fileGuardPolicy(actor, cmd.MachineID, cmd.Root, "file.write")
	if code != "" {
		// shape-only 拒绝无条件回发起连接（不过 scope 复核），见 onFileReadRequest 注释。
		a.deliverFileError(cmd.MachineID, cmd.ReqID, wire.TypeFileWriteResponse, wire.FileWriteResponse{
			ReqID: cmd.ReqID, RelPath: cmd.RelPath, Status: wire.FileStatusError, Error: "无权限或机器离线",
		})
		return
	}
	cmd.WorkspacePolicy = policy
	// 编辑也必须先上传 OSS，禁止通过控制帧携带正文。
	if cmd.ContentB64 != "" || cmd.Mode != wire.FileModePresigned || a.fileXferMode() != wire.FileModePresigned {
		a.deliverFileError(cmd.MachineID, cmd.ReqID, wire.TypeFileWriteResponse, wire.FileWriteResponse{ReqID: cmd.ReqID, RelPath: cmd.RelPath, Status: wire.FileStatusError, Error: "file_transfer_unavailable"})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	key := fileXferKey(archiveUserID(actor), cmd.Ref)
	err := a.completeFileTransfer(ctx, key, cmd.Ref)
	if err == nil {
		cmd.GetURL, err = a.fileXferGetURL(ctx, key, ext.TeamFileWorkspace)
	}
	if err != nil || cmd.GetURL == "" {
		a.deliverFileError(cmd.MachineID, cmd.ReqID, wire.TypeFileWriteResponse, wire.FileWriteResponse{ReqID: cmd.ReqID, RelPath: cmd.RelPath, Status: wire.FileStatusError, Error: "file_transfer_unavailable"})
		return
	}

	a.audit.Log(AuditEntry{Kind: AuditFileWrite, MachineID: cmd.MachineID, Actor: actor, Detail: textx.TruncForAudit(cmd.RelPath)})
	// Older daemons already understand OSS FilePutCommit. Never send them an
	// empty ContentB64 FileWriteRequest: they would overwrite the file with zero bytes.
	a.fileReqs.bindWrite(cmd.ReqID, cmd.MachineID)
	commit := wire.FilePutCommit{ReqID: cmd.ReqID, MachineID: cmd.MachineID, Root: cmd.Root, RelPath: cmd.RelPath, Mode: wire.FileModePresigned, Ref: cmd.Ref, GetURL: cmd.GetURL, Digest: cmd.Digest, Overwrite: true, WorkspacePolicy: policy}
	if f, err := wire.NewFrame(wire.TypeFilePutCommit, commit); err == nil {
		a.routeToDaemon(cmd.MachineID, f)
	}

}

// onFileReadResponse / onFileWriteResponse —— 补 machineId，**只定向回发起连接**（
// 文件内容 / 写结果不带可判定绝对路径，按机器级广播会泄露给收窄 grantee；走 deliverFileResponse 据 reqId 定向 +
// effectiveScope 复核）。
func (a *App) onFileReadResponse(machineID string, ev wire.FileReadResponse) {
	ev.ContentB64 = "" // File bytes are never forwarded over the control channel.
	if ev.Status == wire.FileStatusOK && (ev.Mode != wire.FileModePresigned || ev.Ref == "") && !ev.Binary {
		ev.Status = wire.FileStatusError
		ev.Error = "file_transfer_unavailable"
		ev.Ref = ""
		ev.GetURL = ""
		ev.ContentB64 = ""
	}

	ev.MachineID = machineID
	// daemon 走了富预览旁路（presigned 模式回 Ref）→ 核对回报的对象、据 nonce 铸预签名 GET 回填给 web
	// （镜像 onFileGetResponse）；未走旁路（Mode 空，内联/非富预览响应）零回归、原样定向投递。
	if ev.Status == wire.FileStatusOK && ev.Mode == wire.FileModePresigned && ev.Ref != "" {
		origin, ok := a.fileReqs.get(ev.ReqID)
		if !ok || origin.machineID != machineID {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		key := fileXferKey(archiveUserID(origin.actor), ev.Ref)
		var err error
		code, retry := "", false
		switch {
		case origin.cacheScope != "":
			// 这一趟签发了复用范围：与下载同一把尺（verifyTrackedTransfer）。交回上次那份时还得剩够看完的时间，
			// 不够就让网页强制重传一次。
			size := ev.Size
			ev.CacheHit, code, retry = a.verifyTrackedTransfer(ctx, origin, origin.cacheScope, ev.Ref, ev.Digest, size, filePreviewMinRemaining)
		case origin.transferRef != "" && ev.Ref != origin.transferRef:
			// 没签发复用范围的一趟，只能交回它自己预铸的那个位。
			code = "file_transfer_expired"
		default:
			// 不复用的一趟（含升级前签出、清理队列里没登记的位）：沿用 completeFileTransfer 的老口径。
			err = a.completeFileTransfer(ctx, key, ev.Ref)
		}
		if code != "" {
			ev.Status, ev.Error, ev.RetryUpload, ev.CacheHit = wire.FileStatusError, code, retry, false
			ev.Ref, ev.Digest = "", ""
		} else {
			var url string
			if err == nil {
				url, err = a.fileXferGetURL(ctx, key, ext.TeamFileBrowser)
			}
			if err != nil || url == "" {
				a.log.Warn("relay: 预览旁路铸预签名 GET 失败", zap.Error(err))
				ev.Status = wire.FileStatusError
				ev.Error = "file_transfer_unavailable"
			} else {
				ev.GetURL = url
			}
		}
	}
	a.deliverFileResponse(machineID, ev.ReqID, wire.TypeFileReadResponse, ev, true)
}

func (a *App) onFileWriteResponse(machineID string, ev wire.FileWriteResponse) {
	ev.MachineID = machineID
	a.deliverFileResponse(machineID, ev.ReqID, wire.TypeFileWriteResponse, ev, true)
}

// putAuditDetail 拼投喂审计摘要：relPath + sha256 前 12 位（有 digest 时， 完整性留证，接 E12）。
func putAuditDetail(relPath, digest string) string {
	d := textx.TruncForAudit(relPath)
	if len(digest) >= 12 {
		d += " sha256=" + digest[:12]
	}
	return d
}

// fileOpAuditKind 把整理操作映射到审计 kind。
func fileOpAuditKind(op string) AuditKind {
	switch op {
	case "mkdir":
		return AuditFileMkdir
	case "delete":
		return AuditFileDelete
	case "rename":
		return AuditFileRename
	case "move":
		return AuditFileMove
	default:
		return AuditFilePut
	}
}

// ── daemon → relay 上行结果帧 ──

// onFileTreeResponse / onFilePutResult / onFileOpResult —— 纯转发，补 machineId、按 owner 定向回推。
func (a *App) onFileTreeResponse(machineID string, ev wire.FileTreeResponse) {
	ev.MachineID = machineID
	// 响应侧路径级收窄：FileTreeResponse 带 ev.Root（绝对工作区），grantee 不得收到
	// owner 浏览的 scope 外文件树（Entries 含文件/目录名）。owner / 整机分享放行 = 零回归。
	a.broadcastFilePathScoped(machineID, ev.Root, wire.TypeFileTreeResponse, ev)
}

func (a *App) unwatchFileTree(watch wire.FileTreeUnwatch) {
	if frame, err := wire.NewFrame(wire.TypeFileTreeUnwatch, watch); err == nil {
		a.routeToDaemon(watch.MachineID, frame)
	}
}

func (a *App) onFilePutResult(machineID string, ev wire.FilePutResult) {
	if o, ok := a.fileReqs.get(ev.ReqID); ok && o.machineID == machineID && o.writeViaPut {
		a.onFileWriteResponse(machineID, wire.FileWriteResponse{ReqID: ev.ReqID, RelPath: ev.RelPath, Status: ev.Status, Error: ev.Error})
		return
	}

	ev.MachineID = machineID
	a.deliverFileResponse(machineID, ev.ReqID, wire.TypeFilePutResult, ev, true)
}

func (a *App) onFileOpResult(machineID string, ev wire.FileOpResult) {
	ev.MachineID = machineID
	a.deliverFileResponse(machineID, ev.ReqID, wire.TypeFileOpResult, ev, true)
}

// onFileGetResponse —— daemon 上报字节已就绪：presigned 模式 relay 据 nonce 铸预签名 GET 给 web；
// relay 模式 ref=blob dataRef，web 凭 account 身份经 /v1/files/get/:ref 拉。
func (a *App) onFileGetResponse(machineID string, ev wire.FileGetResponse) {
	if ev.Status == wire.FileStatusOK && ev.Mode != wire.FileModePresigned {
		ev.Status = wire.FileStatusError
		ev.Error = "file_transfer_unavailable"
		ev.Ref = ""
		ev.GetURL = ""
	}

	ev.MachineID = machineID
	origin, originOK := a.fileReqs.get(ev.ReqID)
	if !originOK || origin.machineID != machineID {
		return // 无可信请求快照即无处安全投递，也不能猜计费归属 / OSS 命名空间
	}
	if ev.Status == "ok" && ev.Mode == wire.FileModePresigned {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		hit, code, retry := a.verifyTrackedTransfer(ctx, origin, fileDownloadScope(origin.actor, origin.owner, machineID), ev.Ref, ev.Digest, ev.Size, 0)
		cancel()
		if code != "" {
			ev.Status = "error"
			ev.Error = code
			ev.RetryUpload = retry
			ev.GetURL = ""
			ev.Ref = ""
			ev.Digest = ""
		} else {
			ev.CacheHit = hit
		}
	}

	// OSS web 文件抽屉下载计入**机器 owner**（daemon↔OSS 计入实际传输字节，无 session
	// 维度）。仅成功就绪才计；owner 空（无主）由 recordOSSTraffic 守门。
	if ev.Status == "ok" && ev.Size > 0 {
		if !origin.ownerSet {
			owner, _, ownerErr := lookupMachineOwner(a.authn, machineID)
			if ownerErr != nil {
				ev.Status = "error"
				ev.Error = "机器归属校验暂不可用，请稍后重试"
			} else {
				origin.owner, origin.ownerSet = owner, true
			}
		}
		if ev.Status == "ok" && origin.owner != "" {
			a.recordOSSTraffic(origin.owner, ev.Size)
		}
	}
	if ev.Status == "ok" && ev.Mode == wire.FileModePresigned && ev.Ref != "" {
		key := fileXferKey(archiveUserID(origin.actor), ev.Ref)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		url, err := a.fileXferGetURL(ctx, key, ext.TeamFileBrowser)
		if err != nil || url == "" {
			a.log.Warn("relay: 下载铸预签名 GET 失败", zap.Error(err))
			ev.Status = "error"
			ev.Error = "中转件不可达"
		} else {
			ev.GetURL = url
		}
	}
	a.deliverFileResponse(machineID, ev.ReqID, wire.TypeFileGetResponse, ev, true)
}

func fileReadPreviewKind(name string) string { kind, _ := wire.PreviewKindOf(name); return kind }
