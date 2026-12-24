package daemon

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/wire"
)

// secret_guard_setup.go —— 出口守卫与本机登录身份：核心的输出链路、运行时密钥与插件交付的值共用（密钥交付本身见 secret_setup.go）。

// daemonBinEnv 把 daemon 可执行文件的绝对路径交给会话（`$KITE_DAEMON_BIN secret run …`）。不是机密。
const daemonBinEnv = "KITE_DAEMON_BIN"

// initSecretGuard 在建链接时、插件启动之前调用一次：生成这次进程的 bootID，建本机登录身份的来源与出口守卫。守卫全机生效，运行时密钥与
// 插件交付的值都经它遮挡；锁页池与守卫建不起来时 secretGuardUnavailable 给出原因（这项能力在本机关闭）。
func (l *RelayLink) initSecretGuard(store keyringStore) {
	l.bootID = newBootID()
	l.secretOwner = newSecretOwnerSub(l, store)
	l.lockedMemory = planLockedMemory(l.cfg.ContainerMode, memlockSoftLimit())
	l.secretPool, l.secretGuard, l.secretGuardUnavailable, l.secretPoolFailure = buildSecretGuard(store, l.lockedMemory, l.log)
	if l.secretGuard != nil {
		// 出口守卫全机生效：即便本机这项能力关着（例如锁页池这次没建起来），上次交付留下的指纹照样遮挡。
		installSecretEgress(l.secretGuard, nil)
		// 守卫里有指纹密钥、可能还有交付的值：同用户的其它进程不得读 daemon 的内存与环境。
		if err := secretDaemonHarden(); err != nil {
			l.log.Warn("设置 daemon 不可 dump 失败", zap.Error(err))
		}
	}
}

// attachGuardSink 给出口守卫接上回调（可落盘内容变了、某会话撞到遮挡）。只允许一个插件接，第二个让启动失败。
func (l *RelayLink) attachGuardSink(sink daemonext.GuardSink) {
	if l.guardSinkAttached {
		panic(errors.New("a second daemon plugin attaches the secret guard sink"))
	}
	l.guardSinkAttached = true
	installSecretEgress(l.secretGuard, &sink)
}

// newBootID 是一次 daemon 进程的随机标识。
func newBootID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// buildSecretGuard 建守卫：锁页池优先；池建不起来时退到不锁页的池，只装上次落盘的指纹做遮挡（不收新值）。
// unavail 非空表示这项能力在本机关闭；末项是守卫没锁成页的原因。
func buildSecretGuard(store keyringStore, plan lockedMemoryPlan, log *zap.Logger) (*secretmem.Pool, *secretguard.Guard, wire.SecretErrorCode, error) {
	var unavail wire.SecretErrorCode
	if !mcpPeerCredSupported {
		unavail = wire.SecretErrUnsupportedSession
	}
	if !plan.SecretDelivery && unavail == "" {
		unavail = wire.SecretErrUnavailable
	}
	pool, perr := secretmem.New(plan.GuardBytes)
	if perr != nil {
		if unavail == "" {
			unavail = wire.SecretErrUnavailable
		}
		log.Info("锁页内存池不可用，密钥交付在本机关闭", zap.Error(perr))
		pool = secretmem.NewUnlocked(plan.GuardBytes)
	}
	key, degraded, kerr := store.loadGuardKey()
	if kerr != nil || len(key) != 32 {
		log.Warn("取不到过滤密钥，密钥交付在本机关闭", zap.Error(kerr))
		_ = pool.Close()
		return nil, nil, wire.SecretErrUnavailable, perr
	}
	guard, gerr := secretguard.New(secretguard.Options{Pool: pool, Key: key, PersistLowEntropy: !degraded, ExactMaxLen: plan.GuardExactMax})
	clear(key)
	if gerr != nil {
		_ = pool.Close()
		return nil, nil, wire.SecretErrUnavailable, perr
	}
	return pool, guard, unavail, perr
}

// emitSecretFrame 是管理器的上行：走普通发送队列（出口守卫照样经过；secret.* 帧里只有 id 与元数据）。
func (l *RelayLink) emitSecretFrame(f wire.Frame) bool {
	return l.enqueueOrdinaryJSON(f) == 1
}

// ---- 本机登录身份的账号 id（HPKE 的 AAD 用）----
//
// 使用独立账号服务时，账号 id 只认本机自己从账号服务拿到的凭证（JWT 的 sub），**不取 relay 帧里的任何字段**——relay 是被防的一方，
// 交付的 AAD 里若用它说的账号，被攻破的 relay 就能把别人密封的值塞给这台电脑。
//
// 来源按顺序：① 设备授权 / 静默续期时记下的；② 老机器（入册早于这项能力、或当前安装 profile 从没记过）
// 用 refresh token 向账号服务静默换一次凭证，读出 sub 记下；③ refresh token 没有或已被账号服务拒绝（有效期 30 天，
// 老机器上多半早就过了）时只能让用户在浏览器里重新登录一次：起一次只为确认身份的设备授权，不动 relay 入册、
// 不换 per-machine token。
//
// 组合打开 OwnerFromRelay 时（单人版没有独立账号服务，relay 签发身份并持有密钥明文），
// 只用本机机器令牌向 relay 查账号 id，结果只存在进程内存里。

// errOwnerNeedsLogin 表示本机没有办法静默拿到账号 id，得用户重新登录一次。
var errOwnerNeedsLogin = errors.New("owner identity needs login")

// ownerLoginPrompt 是一次进行中的重新登录：用户在浏览器打开 URL 授权即可（URL 已带机器码）。
type ownerLoginPrompt struct {
	URL       string
	Code      string
	ExpiresAt time.Time
}

type secretOwnerSub struct {
	l          *RelayLink
	store      keyringStore
	mu         sync.Mutex
	fromRelay  bool
	relayOwner func(ctx context.Context) (string, error)
	relayCache struct{ key, sub string }
	// refresh 可注入（测试）：用 refresh token 换一份账号凭证，返回 (accessToken, 新 refresh token)。
	refresh func(ctx context.Context, refreshToken string) (string, string, error)
	// startLogin / waitLogin 可注入（测试）：起一次只为确认身份的设备授权，并等用户授权完成。
	startLogin func(ctx context.Context) (*DeviceCodeStart, error)
	waitLogin  func(ctx context.Context, start *DeviceCodeStart) (*TokenPair, error)
	now        func() time.Time
	// authOrigins 是本机信任的授权页 origin（账号服务自己的，加上配置里显式列入的）：授权地址必须精确落在其中之一。
	// 只来自本机配置。
	authOrigins []string

	loginMu sync.Mutex
	login   *ownerLoginPrompt // 进行中的重新登录；授权完成、失败或过期后清空
}

func newSecretOwnerSub(l *RelayLink, store keyringStore) *secretOwnerSub {
	o := &secretOwnerSub{l: l, store: store, now: time.Now, fromRelay: ownerFromRelay()}
	o.relayOwner = func(ctx context.Context) (string, error) {
		if l == nil || l.cfg == nil {
			return "", errors.New("relay identity: missing daemon config")
		}
		return fetchRelayOwner(ctx, l.cfg)
	}
	if l != nil && l.cfg != nil {
		var dropped []string
		o.authOrigins, dropped = authorizationOrigins(l.cfg.enrollment.AccountBaseURL, l.cfg.enrollment.AuthOrigins)
		if len(dropped) > 0 && l.log != nil {
			l.log.Warn("授权页 origin 的配置不合格，已忽略（只认 https，或回环地址的 http，且不带路径）", zap.Strings("dropped", dropped))
		}
	}
	account := func() (*AccountClient, error) {
		if l == nil || l.cfg == nil || l.cfg.enrollment.AccountBaseURL == "" {
			return nil, errors.New("没有账号服务地址")
		}
		return NewAccountClient(l.cfg.enrollment.AccountBaseURL, l.cfg.enrollment.OAuthClientID, "kite"), nil
	}
	o.refresh = func(ctx context.Context, rt string) (string, string, error) {
		ac, err := account()
		if err != nil {
			return "", "", err
		}
		pair, err := ac.Refresh(ctx, rt)
		if err != nil {
			return "", "", err
		}
		return pair.AccessToken, pair.RefreshToken, nil
	}
	o.startLogin = func(ctx context.Context) (*DeviceCodeStart, error) {
		ac, err := account()
		if err != nil {
			return nil, err
		}
		// 只为确认「登录的是哪个账号」：只申请身份权限，不带 kite 等其它权限。
		return ac.StartDeviceCode(ctx, ownerLoginScopes, DeviceStartMeta{
			MachineID: l.cfg.MachineID, Fingerprint: l.cfg.Fingerprint, Hostname: l.cfg.Hostname,
			OS: runtime.GOOS, Platform: runtime.GOOS + "/" + runtime.GOARCH,
		})
	}
	o.waitLogin = func(ctx context.Context, start *DeviceCodeStart) (*TokenPair, error) {
		ac, err := account()
		if err != nil {
			return nil, err
		}
		return ac.WaitDeviceAuthorized(ctx, start.DeviceCode, time.Duration(start.Interval)*time.Second, deviceFlowDeadline)
	}
	return o
}

// get 返回本机登录身份的账号 id。拿不到静默补救的办法时返回的错误 errors.Is(errOwnerNeedsLogin)；
// 其它错误（账号服务暂时连不上）稍后重试即可。
func (o *secretOwnerSub) get(ctx context.Context) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.fromRelay {
		return o.getFromRelay(ctx)
	}
	if sub, err := o.store.loadOwnerSub(); err == nil && strings.TrimSpace(sub) != "" {
		return strings.TrimSpace(sub), nil
	}
	if o.l != nil {
		// 与静默续期共用：读 refresh token、换凭证、存回轮换后的新值是一整段，不和那条路交错。
		o.l.refreshMu.Lock()
		defer o.l.refreshMu.Unlock()
	}
	rt, err := o.store.LoadRefreshToken()
	if err != nil || strings.TrimSpace(rt) == "" {
		return "", fmt.Errorf("%w: 本机没有可用的刷新凭证", errOwnerNeedsLogin)
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	access, newRT, err := o.refresh(cctx, rt)
	if err != nil {
		var se *accountStatusError
		if errors.As(err, &se) && se.credentialRejected() {
			return "", fmt.Errorf("%w: 刷新凭证已被账号服务拒绝（%d）", errOwnerNeedsLogin, se.Status)
		}
		return "", err
	}
	// refresh token 可能被服务端轮换：新值必须落下，否则下次静默续期会拿着作废的那一枚。
	if strings.TrimSpace(newRT) != "" && newRT != rt {
		if serr := o.store.SaveRefreshToken(newRT); serr != nil && o.l != nil && o.l.log != nil {
			o.l.log.Warn("保存轮换后的 refresh token 失败", zap.Error(serr))
		}
	}
	sub := jwtSubject(access)
	if sub == "" {
		return "", errors.New("账号凭证里没有账号 id")
	}
	_ = o.store.saveOwnerSub(sub)
	return sub, nil
}

// getFromRelay is called with o.mu held.
func (o *secretOwnerSub) getFromRelay(ctx context.Context) (string, error) {
	if o.l == nil || o.l.cfg == nil {
		return "", errors.New("relay identity: missing daemon config")
	}
	cfg := o.l.cfg
	digest := sha256.Sum256([]byte(cfg.Token))
	key := cfg.MachineID + ":" + hex.EncodeToString(digest[:8])
	if o.relayCache.key == key && o.relayCache.sub != "" {
		return o.relayCache.sub, nil
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	sub, err := o.relayOwner(cctx)
	if err != nil {
		return "", err
	}
	o.relayCache.key, o.relayCache.sub = key, sub
	return sub, nil
}

// ensureLogin 起一次只为确认身份的设备授权；已有一次在进行（没过期）就复用，不重复向账号服务要码。
func (o *secretOwnerSub) ensureLogin(ctx context.Context) (*ownerLoginPrompt, error) {
	o.loginMu.Lock()
	defer o.loginMu.Unlock()
	if o.login != nil && o.now().Before(o.login.ExpiresAt) {
		p := *o.login
		return &p, nil
	}
	o.login = nil
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	start, err := o.startLogin(cctx)
	if err != nil {
		return nil, err
	}
	target := start.VerificationURIComplete
	if target == "" {
		target = start.VerificationURI
	}
	// 给用户看的授权地址和机器码来自账号服务的响应：先核对再用。地址必须是 https、不带用户信息、
	// origin 精确等于本机配置的授权 origin；机器码只能是字母数字和短横线。不合格就当没发起成功。
	if err := validateAuthorizationURL(target, o.authOrigins); err != nil {
		return nil, fmt.Errorf("账号服务给的授权地址不可信：%w", err)
	}
	if !validUserCode(start.UserCode) {
		return nil, errors.New("账号服务给的机器码格式不对")
	}
	ttl := time.Duration(start.ExpiresIn) * time.Second
	if ttl <= 0 || ttl > deviceFlowDeadline {
		ttl = deviceFlowDeadline
	}
	p := &ownerLoginPrompt{URL: target, Code: start.UserCode, ExpiresAt: o.now().Add(ttl)}
	o.login = p
	if o.l != nil && o.l.log != nil {
		o.l.log.Info("本机需要重新登录一次才能接收密钥，已发起确认身份的授权", zap.String("url", start.VerificationURI), zap.String("userCode", start.UserCode))
	}
	// 授权在后台等：用户什么时候完成都行，完成后下一次请求直接通过。
	go o.finishLogin(start, p)
	cp := *p
	return &cp, nil
}

func (o *secretOwnerSub) finishLogin(start *DeviceCodeStart, p *ownerLoginPrompt) {
	ctx, cancel := context.WithTimeout(context.Background(), deviceFlowDeadline+time.Minute)
	defer cancel()
	pair, err := o.waitLogin(ctx, start)
	o.loginMu.Lock()
	if o.login == p {
		o.login = nil
	}
	o.loginMu.Unlock()
	if err != nil {
		if o.l != nil && o.l.log != nil {
			o.l.log.Info("确认身份的授权没有完成", zap.Error(err))
		}
		return
	}
	sub := jwtSubject(pair.AccessToken)
	if sub == "" {
		if o.l != nil && o.l.log != nil {
			o.l.log.Warn("确认身份的授权完成了，但账号凭证里没有账号 id")
		}
		return
	}
	// 落盘与 get 读盘共用一把锁：读的一方不会看到账号 id 写了一半。
	o.mu.Lock()
	// 这次授权只申请了身份权限，只用来读出账号 id：换到的刷新凭证不保存。保存它会顶掉本机原来的刷新凭证，
	// 而本机的静默续期要的是带 kite 权限的那一份。
	serr := o.store.saveOwnerSub(sub)
	o.mu.Unlock()
	if serr != nil {
		if o.l != nil && o.l.log != nil {
			o.l.log.Warn("记下账号 id 失败", zap.Error(serr))
		}
		return
	}
	if o.l != nil && o.l.runtimeKeys != nil && o.l.cfg != nil {
		o.l.runtimeKeys.ReconcileIdentity(sub, o.l.cfg.MachineID)
	}
	if o.l != nil && o.l.log != nil {
		o.l.log.Info("已记下本机登录的账号，可以接收密钥了")
	}
}

// heal 在启动后尽早静默补一次账号 id：老登录趁刷新凭证还在、还没过期时补上，不等到用户已经提交了才发现。
// 只补不登录：补不上不打扰任何人，等真有密钥请求时再提示。
func (o *secretOwnerSub) heal(ctx context.Context) {
	if _, err := o.get(ctx); err != nil && o.l != nil && o.l.log != nil {
		o.l.log.Info("本机还没记下登录的账号，收到密钥请求时会提示重新登录", zap.Error(err))
	}
}

// excludeFromBackup 在 macOS 上把文件排除在 Time Machine 之外（尽力而为）。
func excludeFromBackup(path string) {
	if runtime.GOOS != "darwin" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = newSysCmd(ctx, "tmutil", "addexclusion", path).Run()
}
