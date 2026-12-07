package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/wire"
)

// 宿主上与密钥交付有关的那部分（daemonext.DaemonHost / LocalMCP）：出口守卫、HPKE 与取件、两个钟、
// 本机登录身份、会话凭据与取值对端核对。插件只经这里取用，东西本身都归核心。

func (h daemonPluginHost) SecretGuard() (*secretmem.Pool, *secretguard.Guard, wire.SecretErrorCode) {
	return h.l.secretPool, h.l.secretGuard, h.l.secretGuardUnavailable
}

func (h daemonPluginHost) AttachGuardSink(sink daemonext.GuardSink) { h.l.attachGuardSink(sink) }

func (h daemonPluginHost) BootID() string { return h.l.bootID }

func (h daemonPluginHost) LiveSessions() []string {
	if h.l.sup == nil {
		return nil
	}
	return h.l.sup.RunningSessionIDs()
}

func (h daemonPluginHost) SecretClock() daemonext.SecretClock { return realSecretClock{} }

func (h daemonPluginHost) NewSecretKeys(pool *secretmem.Pool) (daemonext.SecretKeys, error) {
	keys, err := newSecretKeyMaterial(pool)
	if err != nil {
		return nil, err
	}
	return secretKeysHandle{keys}, nil
}

func (h daemonPluginHost) PickUp(ctx context.Context, locator, pickupHeader string) (daemonext.SealedDelivery, error) {
	sealed, err := (&secretPickupClient{}).pickup(ctx, locator, pickupHeader)
	if errors.Is(err, errPickupGone) {
		return daemonext.SealedDelivery{}, daemonext.ErrPickupGone
	}
	return daemonext.SealedDelivery{Suite: sealed.Suite, Enc: sealed.Enc, Ct: sealed.Ct}, err
}

func (h daemonPluginHost) OwnerSub(ctx context.Context) (string, error) {
	return h.l.secretOwner.get(ctx)
}

func (h daemonPluginHost) OwnerNeedsLogin(err error) bool { return errors.Is(err, errOwnerNeedsLogin) }

func (h daemonPluginHost) EnsureOwnerLogin(ctx context.Context) (*daemonext.OwnerLoginPrompt, error) {
	p, err := h.l.secretOwner.ensureLogin(ctx)
	if err != nil {
		return nil, err
	}
	return &daemonext.OwnerLoginPrompt{URL: p.URL, Code: p.Code, ExpiresAt: p.ExpiresAt}, nil
}

func (h daemonPluginHost) HealOwner(ctx context.Context) {
	if h.l.secretOwner != nil {
		h.l.secretOwner.heal(ctx)
	}
}

func (h daemonPluginHost) PeerCredSupported() bool { return mcpPeerCredSupported }

func (h daemonPluginHost) CredentialDir() string {
	if p := credFilePath(); p != "" {
		return filepath.Dir(p)
	}
	return ""
}

func (h daemonPluginHost) ExcludeFromBackup(path string) { excludeFromBackup(path) }

// secretKeysHandle 把一份密钥材料交给插件：插件只经这几个方法用它。
type secretKeysHandle struct{ k *secretKeyMaterial }

func (s secretKeysHandle) Zero()                      { s.k.zero() }
func (s secretKeysHandle) RegenPickup() error         { return s.k.regenPickup() }
func (s secretKeysHandle) PublicKey() (string, error) { return s.k.publicKey() }
func (s secretKeysHandle) Verifier() string           { return s.k.verifier() }
func (s secretKeysHandle) Locator() string            { return s.k.locator() }
func (s secretKeysHandle) PickupHeader() string       { return s.k.pickupHeader() }
func (s secretKeysHandle) OpenDelivery(suite, enc, ct string, aad []byte) ([]byte, error) {
	return s.k.openDelivery(suite, enc, ct, aad)
}

// SecretEligible 见 daemonext.SessionIdentity。
func (ident *mcpIdentity) SecretEligible() bool { return ident.isSecretEligible() }

// SecretIneligibleReason 见 daemonext.SecretIneligibility。可投递时返回空。
func (ident *mcpIdentity) SecretIneligibleReason() string {
	if ident == nil || ident.isSecretEligible() {
		return ""
	}
	ident.mu.Lock()
	defer ident.mu.Unlock()
	return ident.secretIneligible
}

var _ daemonext.SecretIneligibility = (*mcpIdentity)(nil)

// sessionIdentity 把核心的凭据交给插件：没有凭据时给 nil 接口，不给包着空指针的接口。
func sessionIdentity(ident *mcpIdentity) daemonext.SessionIdentity {
	if ident == nil {
		return nil
	}
	return ident
}

// 本机 MCP 服务交给插件工具与 socket 处理的那一面（daemonext.LocalMCP）。

func (s *mcpServer) Logger() *zap.Logger { return s.log }

func (s *mcpServer) SessionID(ctx context.Context) string { return mcpSessionIDFrom(ctx) }

func (s *mcpServer) Identity(ctx context.Context) daemonext.SessionIdentity {
	return sessionIdentity(mcpIdentityFrom(ctx))
}

func (s *mcpServer) CurrentIdentity(sessionID string) daemonext.SessionIdentity {
	return sessionIdentity(s.identities.lookup(sessionID))
}

func (s *mcpServer) RelayAttached() bool { return s.del != nil }

func (s *mcpServer) ActionCall(ctx context.Context, sessionID, method string, raw json.RawMessage) (wire.ActionToolResponse, error) {
	return s.del.ActionCall(ctx, sessionID, method, raw)
}

// secretFetchPeer 是取值第一拍认下的对端：第二拍拿它确认对端没变。
type secretFetchPeer struct {
	peer  mcpPeer
	start time.Time
}

func (p *secretFetchPeer) PID() int { return p.peer.pid }

// Still 确认对端还是第一拍那个进程：有 pidfd 用 pidfd，没有就比启动时间。
func (p *secretFetchPeer) Still() bool {
	if p.peer.alive != nil {
		return p.peer.alive()
	}
	cur, ok := mcpProcStartTime(p.peer.pid)
	return ok && !p.start.IsZero() && cur.Equal(p.start)
}

func (p *secretFetchPeer) Release() { p.peer.release() }

// VerifyFetchPeer 在请求取值前验证对端身份。这里单独实现校验，
// mcpIdentity.verifyPeer：它在「不是 unix 连接」「平台拿不到对端凭据」「expectTree=false」时直接放行，
// 那对取值是不可接受的降级。失败时对端句柄已释放。
//
// sessionKey 为空时按 G2 走「进程树认对话」：调用方已按请求号查出它所属的对话（sessionID），
// 这里只按对端 PID 沿父链向上找最近的已登记会话根，要求找到的就是这个对话的根且没被换过。
// 会话凭据只用于云鸢工具调用，不再要求出现在取值命令的环境里。
func (srv *mcpServer) VerifyFetchPeer(conn net.Conn, sessionID, sessionKey string, acceptedAt time.Time) (int, daemonext.FetchPeer, daemonext.SessionIdentity) {
	if strings.TrimSpace(sessionKey) == "" {
		return srv.verifyFetchPeerByTree(conn, sessionID, acceptedAt)
	}
	// 5 先于 1：会话类型挂在凭据上，先得认出是哪份凭据。顺序不影响结果——任何一步失败的回应都一样。
	ident := srv.identities.strictKeyLookup(sessionID, sessionKey)
	if ident == nil {
		return 5, nil, nil
	}
	// 1. 会话类型属于开放类型（起会话时定下）。
	if !ident.isSecretEligible() {
		return 1, nil, nil
	}
	// 2. 连接必须是 unix socket。
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return 2, nil, nil
	}
	// 3. 平台拿得到对端凭据。
	if !mcpPeerCredSupported {
		return 3, nil, nil
	}
	// 4. 凭据要求进程树核对，且根 PID 已登记（不等：取值时会话早就起来了）。
	ident.mu.Lock()
	expectTree, root, rootStart := ident.expectTree, ident.rootPID, ident.rootStart
	ident.mu.Unlock()
	if !expectTree || root <= 1 || rootStart.IsZero() {
		return 4, nil, nil
	}
	// 6. 对端：本用户；连接建立时那个进程还活着；是会话根进程的后代；根进程没被换过。
	peer, err := mcpPeerCred(uc)
	if err != nil || peer.pid <= 0 {
		return 6, nil, nil
	}
	fp := &secretFetchPeer{peer: peer}
	fail := func() (int, daemonext.FetchPeer, daemonext.SessionIdentity) {
		peer.release()
		return 6, nil, nil
	}
	if !mcpPeerUIDAllowed(peer.uid) {
		return fail()
	}
	if start, ok := mcpProcStartTime(peer.pid); ok {
		fp.start = start
	}
	if peer.alive != nil {
		if !peer.alive() {
			return fail()
		}
	} else if fp.start.IsZero() || mcpPeerStartedAfter(fp.start, acceptedAt) {
		return fail()
	}
	if cur, ok := mcpProcStartTime(root); !ok || !cur.Equal(rootStart) {
		return fail()
	}
	if !mcpPIDWithinTree(peer.pid, root) {
		return fail()
	}
	return 0, fp, ident
}

// verifyFetchPeerByTree 是不带会话凭据时的核对：对端必须落在这个对话的进程树里，
// 且这个对话的根是离对端最近的一个已登记会话根（嵌套对话里，内层的请求不能拿外层的值）。
func (srv *mcpServer) verifyFetchPeerByTree(conn net.Conn, sessionID string, acceptedAt time.Time) (int, daemonext.FetchPeer, daemonext.SessionIdentity) {
	// 2. 连接必须是 unix socket。
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return 2, nil, nil
	}
	// 3. 平台拿得到对端凭据。
	if !mcpPeerCredSupported {
		return 3, nil, nil
	}
	peer, err := mcpPeerCred(uc)
	if err != nil || peer.pid <= 0 {
		return 6, nil, nil
	}
	fp := &secretFetchPeer{peer: peer}
	fail := func(step int) (int, daemonext.FetchPeer, daemonext.SessionIdentity) {
		peer.release()
		return step, nil, nil
	}
	if !mcpPeerUIDAllowed(peer.uid) {
		return fail(6)
	}
	if start, ok := mcpProcStartTime(peer.pid); ok {
		fp.start = start
	}
	if peer.alive != nil {
		if !peer.alive() {
			return fail(6)
		}
	} else if fp.start.IsZero() || mcpPeerStartedAfter(fp.start, acceptedAt) {
		return fail(6)
	}
	// 4. 沿父链找最近的已登记会话根；找到的必须是这个请求所属的对话。
	ident, root, rootStart, ok := srv.identities.nearestSessionRoot(peer.pid)
	if !ok || ident == nil || ident.sessionID != sessionID {
		return fail(5)
	}
	if !ident.isSecretEligible() {
		return fail(1)
	}
	if cur, ok := mcpProcStartTime(root); !ok || !cur.Equal(rootStart) {
		return fail(4)
	}
	if !mcpPIDWithinTree(peer.pid, root) {
		return fail(6)
	}
	return 0, fp, ident
}
