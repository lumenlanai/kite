package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/archivestore"
	"github.com/lumenlanai/kite/wire"
)

// remote_file_transfer.go —— 跨机文件传输的 relay 侧。
//
// 拓扑：agent 所在 daemon-A →（slot：relay 铸会话作用域 OSS 预签名 URL）→ 大字节 daemon↔OSS 直连 →
// （put/read 控制帧：relay 授权 + 路由）→ 目标 daemon-B。**大内容不进 relay**（OSS 未配时诚实回退
// relay blob 中转，受 maxBlobBytes 约束）。
//
// 安全面（对齐 remote_routing.go 同一套门，不新开旁路）：
//   - put/read 走 dispatchRemoteWrite：sameOwner 强校验 + 订阅锁 + crossAuthz.Decide 四粒度 + park 等审批。
//   - daemon 自报的 ossKey **强校验**落在「发起机 owner + 该会话」的 session-files 前缀内——否则 relay
//     会替任意命名空间对象铸预签名 URL（跨租读洞）。
//   - 会话作用域校验：slot / read 铸位前校验 sessionId 存在且其所在机与发起机同 owner（fail-closed）。
//
// 生命周期：签出 URL 前登记 file_xfer_objects；purge 立即删，统一分钟级队列兜底。
// 登记跨重启保留；签名有效期与在途预算内保留删除重试，避免延迟 PUT 重新铸出孤儿。
const sessionFileMaxAge = 24 * time.Hour
const sessionFileHardLifetime = 48 * time.Hour

// sessionFileKey 拼会话作用域临时文件 Key（强制走 KeyBuilder，禁裸拼）：
// kite/u/{userId}/session-files/{sessionId}/{nonce}。会话前缀天然隔离、便于按会话批量清。
func sessionFileKey(userID, sessionID, nonce string) string {
	return archivestore.UserKey(userID, "session-files", sessionID, nonce)
}

// sessionFilePrefix 是某 owner 某会话的临时文件 Key 前缀（含尾 '/'）——daemon 自报 ossKey 的强校验锚。
func sessionFilePrefix(userID, sessionID string) string {
	return archivestore.UserKey(userID, "session-files", sessionID) + "/"
}

// validSessionFileScope 校验 sessionId 形状（进 OSS Key 路径段，须无分隔符/穿越可乘之机）。
// 会话 id 由 daemon 生成（uuid 系），字符集同 validMachineID 口径、上限放宽到 128。
func validSessionFileScope(s string) bool { return archivestore.ValidSessionFileScope(s) }

// Session cache rows use an independent ref hash; key layout and owner checks stay unchanged.
func sessionCacheRef(key string) string {
	sum := sha256.Sum256([]byte("session-cache\x00" + key))
	return hex.EncodeToString(sum[:16])
}
func validTrackedSessionFile(e fileXferObject) bool {
	prefix := sessionFilePrefix(archiveUserID(e.SessionOwner), e.SessionID)
	nonce := strings.TrimPrefix(e.Key, prefix)
	return validSessionFileScope(e.SessionID) && e.Ref == sessionCacheRef(e.Key) &&
		strings.HasPrefix(e.Key, prefix) && validSessionFileScope(nonce) && !e.UploadExpiresAt.IsZero()
}
func (a *App) recordSessionFileKey(ctx context.Context, owner, sessionID, key string) error {
	now := time.Now()
	e := fileXferObject{Ref: sessionCacheRef(key), Key: key, Scope: fileDownloadScope("session-cache", owner, sessionID),
		SessionOwner: owner, SessionID: sessionID, UploadExpiresAt: now.Add(cachePutURLTTL), ExpiresAt: now.Add(sessionFileHardLifetime)}
	if !validTrackedSessionFile(e) {
		return fmt.Errorf("invalid session cache key")
	}
	return a.fileXferObjects.Save(ctx, e)
}
func (a *App) signTrackedSessionFilePut(ctx context.Context, owner, sessionID, key string, cacheTagging bool) (string, error) {
	url, err := a.fileXferPutURL(ctx, key, "application/octet-stream", ext.TeamFileWorkspace, cacheTagging)
	if err != nil {
		return "", err
	}
	if err := a.recordSessionFileKey(ctx, owner, sessionID, key); err != nil {
		return "", err
	}
	return url, nil
}

// sessionFileScopeOK 校验发起机对 sessionId 的会话作用域：形状合法 + 会话存在 + 会话所在机与发起机同 owner。
// fail-closed：任一不满足即拒（红线 G1 诚实报错，绝不静默降级到无作用域）。
func (a *App) sessionFileScopeOK(owner, sessionID string) (bool, error) {
	if !validSessionFileScope(sessionID) {
		return false, nil
	}
	sess, ok := a.sessions.Get(sessionID)
	if !ok || !sess.Running || sess.ActionRole == wire.ActionRoleWorker {
		return false, nil
	}
	sessOwner, _, err := lookupMachineOwner(a.authn, sess.MachineID)
	if err != nil {
		return false, err
	}
	return sessOwner == owner, nil
}

// sessionFileKeyInScope 校验 daemon 自报的 ossKey 落在「owner + 该会话」的 session-files 前缀内。
func sessionFileKeyInScope(owner, sessionID, key string) bool {
	if key == "" || !validSessionFileScope(sessionID) {
		return false
	}
	return strings.HasPrefix(key, sessionFilePrefix(archiveUserID(owner), sessionID))
}

// ── slot：daemon 申请会话作用域上传/下载槽（relay 本地铸，不路由、不过授权门）──────────

// handleRemoteFileSlotRequest 处理 remote.filexfer.slot.request。
// 槽只落在发起机 owner 自己的 session-files 命名空间——真正的跨机写/读授权在 put/read 上过
// dispatchRemoteWrite；这里等价「给自己的会话空间要一个中转位」，与 onFilePutInit（web 侧）同性质。
func (a *App) handleRemoteFileSlotRequest(originMachine string, f wire.Frame) {
	var req wire.RemoteFileXferSlotRequest
	if f.Decode(&req) != nil || req.ReqID == "" {
		return
	}
	reply := func(resp wire.RemoteFileXferSlotResponse) {
		resp.ReqID = req.ReqID
		a.sendRemoteToOrigin(originMachine, wire.TypeRemoteFileXferSlotResponse, resp)
	}
	owner, _, ownerErr := lookupMachineOwner(a.authn, originMachine)
	if ownerErr != nil {
		reply(wire.RemoteFileXferSlotResponse{Error: "机器归属校验暂不可用，请稍后重试"})
		return
	}
	scopeOK, scopeErr := a.sessionFileScopeOK(owner, req.SessionID)
	if scopeErr != nil {
		reply(wire.RemoteFileXferSlotResponse{Error: "机器归属校验暂不可用，请稍后重试"})
		return
	}
	if !scopeOK {
		reply(wire.RemoteFileXferSlotResponse{Error: "会话不存在或不属于本机所属账号，无法建立会话作用域传输槽"})
		return
	}
	// 只在传输开始扣一次：上传 slot up、读回 read；put / slot down 是后续步骤。
	if req.Direction == wire.SessionFileUp {
		if !a.presignedFileRateOK(owner, originMachine) {
			reply(wire.RemoteFileXferSlotResponse{Error: "传输过于频繁，请稍后再试"})
			return
		}
	}
	switch req.Direction {
	case wire.SessionFileUp:
		if a.fileXferMode() != wire.FileModePresigned {
			reply(wire.RemoteFileXferSlotResponse{Error: "file_transfer_unavailable"})
			return
		}
		key := sessionFileKey(archiveUserID(owner), req.SessionID, newFileNonce())
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		url, err := a.signTrackedSessionFilePut(ctx, owner, req.SessionID, key, a.hub.DaemonSupportsCachePutTagging(originMachine))
		if err != nil || url == "" {
			a.log.Warn("kite-relay: 会话文件槽铸预签名 PUT 失败，不启用 relay 中转", zap.Error(err))
			reply(wire.RemoteFileXferSlotResponse{Error: "file_transfer_unavailable"})
			return
		}
		reply(wire.RemoteFileXferSlotResponse{Mode: wire.FileModePresigned, OssKey: key, URL: url})
	case wire.SessionFileDown:
		// 下载槽：只对本 owner 本会话前缀内的 key 铸 GET（防替任意命名空间对象铸 URL 的跨租读洞）。
		if !sessionFileKeyInScope(owner, req.SessionID, req.OssKey) {
			a.log.Warn("kite-relay: 会话文件下载槽 ossKey 越出会话命名空间，拒绝",
				zap.String("origin", originMachine), zap.String("ossKey", req.OssKey))
			reply(wire.RemoteFileXferSlotResponse{Error: "ossKey 不在本会话命名空间"})
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		url, err := a.fileXferGetURL(ctx, req.OssKey, ext.TeamFileWorkspace)
		if err != nil || url == "" {
			reply(wire.RemoteFileXferSlotResponse{Error: "中转件不可达"})
			return
		}
		reply(wire.RemoteFileXferSlotResponse{Mode: wire.FileModePresigned, OssKey: req.OssKey, URL: url})
	default:
		reply(wire.RemoteFileXferSlotResponse{Error: "未知 direction（应为 up / down）"})
	}
}

// ── put / read：过 dispatchRemoteWrite 同一套授权闸后路由到目标机 ─────────────────

// handleRemoteFilePutRequest 处理跨机写文件请求。
// relay：形状/大小闸（限次在上传 slot up）→ ossKey 会话命名空间强校验 + 铸 GetURL（presigned）→ dispatchRemoteWrite
// （sameOwner + Decide + park，与 remote.exec **同一套门**）→ 路由目标机。
func (a *App) handleRemoteFilePutRequest(originMachine string, f wire.Frame) {
	var req wire.RemoteFilePutRequest
	if f.Decode(&req) != nil {
		return
	}
	reply := func(status, errMsg string) {
		a.sendRemoteToOrigin(originMachine, wire.TypeRemoteFilePutResponse, wire.RemoteFilePutResponse{
			ReqID: req.ReqID, OriginMachineID: originMachine, TargetMachineID: req.TargetMachineID,
			Status: status, Path: req.Path, Error: errMsg,
		})
	}
	if !a.remoteFileSessionAllowed(originMachine, req.SessionID) {
		reply(wire.RemoteStatusDenied, "session_access_denied")
		return
	}

	if req.ReqID == "" {
		return // 无处回投（dispatchRemoteWrite 同口径丢弃）
	}
	if strings.TrimSpace(req.Path) == "" || !validRelPath(req.Path) {
		reply(wire.RemoteStatusError, "路径为空或形状非法")
		return
	}
	if req.Size > maxFileXferBytes {
		reply(wire.RemoteStatusError, "文件超过上限（50MB）")
		return
	}
	owner, _, ownerErr := lookupMachineOwner(a.authn, originMachine)
	if ownerErr != nil {
		reply(wire.RemoteStatusError, "machine ownership temporarily unavailable")
		return
	}
	req.TargetMachineID, _ = a.resolveTargetAlias(owner, req.TargetMachineID)
	if req.Mode != wire.FileModePresigned || a.fileXferMode() != wire.FileModePresigned {
		reply(wire.RemoteStatusError, "file_transfer_unavailable")
		return
	}

	if req.Mode == wire.FileModePresigned {
		// daemon 自报的 ossKey 强校验：必须落在发起机 owner 该会话的 session-files 前缀内。
		if !sessionFileKeyInScope(owner, req.SessionID, req.OssKey) {
			a.log.Warn("kite-relay: 跨机写文件 ossKey 越出会话命名空间，拒绝",
				zap.String("origin", originMachine), zap.String("ossKey", req.OssKey))
			reply(wire.RemoteStatusDenied, "ossKey 不在本会话命名空间")
			return
		}
		// 上传槽已计次；转交同一对象不再扣，避免上传完成后因额度耗尽而失败。
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		url, err := a.fileXferGetURL(ctx, req.OssKey, ext.TeamFileWorkspace)
		cancel()
		if err != nil || url == "" {
			a.log.Warn("kite-relay: 跨机写文件铸预签名 GET 失败", zap.Error(err))
			reply(wire.RemoteStatusError, "中转件不可达")
			return
		}
		req.GetURL = url
	}
	// OSS 跨机文件 put 计入发起机 owner 的计费账（大字节走 daemon↔OSS 直连不过 relay，无 session 维度）。
	a.recordOSSTraffic(owner, req.Size)
	a.dispatchRemoteWrite(remoteWriteReq{
		reqID:         req.ReqID,
		sessionID:     req.SessionID,
		originMachine: originMachine,
		target:        req.TargetMachineID,
		claimedActor:  req.OriginActor,
		snap:          PendingSnapshot{Path: snapOf(req.Path), ResolvedWorkdir: &SnapValue{}},
		action:        wire.RemoteActionFilePut,
		command:       req.Path,
		auditKind:     AuditRemoteFilePut,
		deniedOp:      "remote.file.put",
		respType:      wire.TypeRemoteFilePutResponse,
		targetPath:    req.Path,
		pathRelative:  true,
		forward: func(_ string, policy *wire.WorkspacePolicy) (wire.Frame, bool) {
			out := req
			out.OriginMachineID = originMachine // 权威覆盖 daemon 自报
			out.WorkspacePolicy = policy
			ff, e := wire.NewFrame(wire.TypeRemoteFilePutRequest, out)
			return ff, e == nil
		},
		reply: reply,
	})
}

// handleRemoteFileReadRequest 处理跨机读文件请求。
// relay：形状闸 → 铸会话作用域上传槽（PutURL+OssKey，presigned；失败/未配 OSS 回退 relay 模式）→
// dispatchRemoteWrite 同一套授权闸 → 路由目标机。目标机读文件上传中转位后回 ossKey/size/digest。
func (a *App) handleRemoteFileReadRequest(originMachine string, f wire.Frame) {
	var req wire.RemoteFileReadRequest
	if f.Decode(&req) != nil {
		return
	}
	reply := func(status, errMsg string) {
		a.sendRemoteToOrigin(originMachine, wire.TypeRemoteFileReadResponse, wire.RemoteFileReadResponse{
			ReqID: req.ReqID, OriginMachineID: originMachine, TargetMachineID: req.TargetMachineID,
			Status: status, Error: errMsg,
		})
	}
	if !a.remoteFileSessionAllowed(originMachine, req.SessionID) {
		reply(wire.RemoteStatusDenied, "session_access_denied")
		return
	}

	if req.ReqID == "" {
		return
	}
	if strings.TrimSpace(req.Path) == "" || !validRelPath(req.Path) {
		reply(wire.RemoteStatusError, "路径为空或形状非法")
		return
	}
	owner, _, ownerErr := lookupMachineOwner(a.authn, originMachine)
	if ownerErr != nil {
		reply(wire.RemoteStatusError, "machine ownership temporarily unavailable")
		return
	}
	req.TargetMachineID, _ = a.resolveTargetAlias(owner, req.TargetMachineID)
	if a.fileXferMode() != wire.FileModePresigned {
		reply(wire.RemoteStatusError, "file_transfer_unavailable")
		return
	}
	req.Mode = wire.FileModePresigned
	req.PutURL, req.OssKey = "", ""
	if a.fileXferMode() == wire.FileModePresigned {
		// presigned 路要求会话作用域成立（key 挂会话前缀）；不成立诚实拒——不静默铸无作用域位。
		scopeOK, scopeErr := a.sessionFileScopeOK(owner, req.SessionID)
		if scopeErr != nil {
			reply(wire.RemoteStatusError, "machine ownership temporarily unavailable")
			return
		}
		if !scopeOK {
			reply(wire.RemoteStatusError, "会话不存在或不属于本机所属账号，无法建立会话作用域传输槽")
			return
		}
		if !a.presignedFileRateOK(owner, originMachine) {
			reply(wire.RemoteStatusError, "传输过于频繁，请稍后再试")
			return
		}
		key := sessionFileKey(archiveUserID(owner), req.SessionID, newFileNonce())
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		url, err := a.signTrackedSessionFilePut(ctx, owner, req.SessionID, key, a.hub.DaemonSupportsCachePutTagging(req.TargetMachineID))
		cancel()
		if err != nil || url == "" {
			a.log.Warn("kite-relay: 跨机读文件铸预签名 PUT 失败", zap.Error(err))
			reply(wire.RemoteStatusError, "file_transfer_unavailable")
			return
		} else {
			req.Mode = wire.FileModePresigned
			req.OssKey = key
			req.PutURL = url
		}
	}
	a.dispatchRemoteWrite(remoteWriteReq{
		reqID:         req.ReqID,
		sessionID:     req.SessionID,
		originMachine: originMachine,
		target:        req.TargetMachineID,
		claimedActor:  req.OriginActor,
		snap:          PendingSnapshot{Path: snapOf(req.Path), ResolvedWorkdir: &SnapValue{}},
		action:        wire.RemoteActionFileRead,
		command:       req.Path,
		auditKind:     AuditRemoteFileRead,
		deniedOp:      "remote.file.read",
		respType:      wire.TypeRemoteFileReadResponse,
		targetPath:    req.Path,
		pathRelative:  true,
		forward: func(_ string, policy *wire.WorkspacePolicy) (wire.Frame, bool) {
			out := req
			out.OriginMachineID = originMachine
			out.WorkspacePolicy = policy
			ff, e := wire.NewFrame(wire.TypeRemoteFileReadRequest, out)
			return ff, e == nil
		},
		reply: reply,
	})
}

// ── 面板事件转发（daemon→relay→web， 数据源）─────────────────────

// onSessionFileEvent 补 MachineID（连接登记身份）+ 发射机与会话同 owner 校验（防跨租向他人面板注噪）
// 后落会话流并广播（同 todo.update：落库让重开会话回放仍见面板终态）。
func (a *App) onSessionFileEvent(machineID string, ev wire.SessionFileEvent) {
	if ev.SessionID == "" {
		return
	}
	sess, ok := a.sessions.Get(ev.SessionID)
	if !ok {
		return // 未知会话：fail-closed 丢弃（不给伪造 sid 的事件开广播口）
	}
	sessOwner, _, sessOwnerErr := lookupMachineOwner(a.authn, sess.MachineID)
	emitOwner, _, emitOwnerErr := lookupMachineOwner(a.authn, machineID)
	if sessOwnerErr != nil || emitOwnerErr != nil {
		a.log.Warn("kite-relay: 会话文件事件归属暂不可用，fail-close 丢弃",
			zap.String("machine", machineID), zap.String("session", ev.SessionID))
		return
	}
	if sessOwner != emitOwner {
		a.log.Warn("kite-relay: 会话文件事件发射机与会话不同 owner，丢弃",
			zap.String("machine", machineID), zap.String("session", ev.SessionID))
		return
	}
	ev.MachineID = machineID
	if ev.At.IsZero() {
		// 老 daemon 不带时刻：补到达时刻，面板至少排得出先后，
		// 而不是把「不知道」显示成 1970。
		ev.At = time.Now().UTC()
	}
	a.streamToWeb(ev.SessionID, wire.TypeSessionFileEvent, ev)
}

// ── purge：会话结束清会话作用域对象（归档自动清）────────────────────

// handleSessionFilesPurge 处理 daemon 的 session.files.purge：按（发射机 owner + 会话）删对象。
// OSS Delete 是网络 IO——goroutine 化，不堵 relay 侧 daemon 读循环。
func (a *App) handleSessionFilesPurge(machineID string, f wire.Frame) {
	var ev wire.SessionFilesPurge
	if f.Decode(&ev) != nil || ev.SessionID == "" {
		return
	}
	owner, _, ownerErr := lookupMachineOwner(a.authn, machineID)
	if ownerErr != nil {
		a.log.Warn("kite-relay: 会话文件清理暂缓——机器归属暂不可用",
			zap.String("machine", machineID), zap.String("session", ev.SessionID), zap.Error(ownerErr))
		return
	}
	go a.purgeSessionFiles(ev.SessionID, owner)
}

// purgeSessionFiles pages the durable queue by owner and session. Failed deletes
// leave their rows intact; successes remain queued while a signed PUT can revive them.
func (a *App) purgeSessionFiles(sessionID, owner string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	n := 0
	after := ""
	for {
		rows, err := a.fileXferObjects.SessionPage(ctx, owner, sessionID, after, 256)
		if err != nil {
			a.log.Warn("session cache purge lookup failed", zap.Error(err))
			break
		}
		if len(rows) == 0 {
			break
		}
		for _, e := range rows {
			after = e.Ref
			if !validTrackedSessionFile(e) {
				continue
			}
			now := time.Now()
			// Terminal event shortens the deadline once, including enough time
			// for an already authorized PUT to finish. A failed delete remains
			// eligible for retry; the original 48-hour bound is never extended.
			deadline := now.Add(fileXferSweepInterval)
			if uploadDeadline := e.UploadExpiresAt.Add(wire.FileTransferTimeout); uploadDeadline.After(deadline) {
				deadline = uploadDeadline
			}
			if deadline.Before(e.ExpiresAt) {
				e.ExpiresAt = deadline
				if err := a.fileXferObjects.Save(ctx, e); err != nil {
					a.log.Warn("session cache final deadline failed", zap.Error(err))
					continue
				}
			}
			if a.deleteTrackedCacheObject(ctx, e, now) {
				n++
			}
		}
		if len(rows) < 256 || ctx.Err() != nil {
			break
		}
	}
	if n > 0 {
		if ef, err := wire.NewFrame(wire.TypeSessionFileEvent, wire.SessionFileEvent{SessionID: sessionID, Status: wire.SessionFileDeleted}); err == nil {
			a.broadcastSessionEvent(sessionID, ef)
		}
	}
	return n
}

// 预签名逻辑传输发起时仅消费一次（上传 slot up / 读回 read）；后续不再扣。
// relay 中转继续由 fileRateOK 消费字节。
func (a *App) presignedFileRateOK(owner, originMachine string) bool {
	if a.presignedFileLimiter == nil {
		return true
	}
	if owner == "" {
		owner = "machine:" + originMachine
	}
	ok, _ := a.presignedFileLimiter.Allow(owner)
	return ok
}
