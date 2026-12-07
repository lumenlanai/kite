package relay

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/lumenlanai/kite/relay/localauth"
)

// 操作密码（二级密码）高危二次确认门（Path P·纯产品安全，非等保因子）：
//
// 把不可满足的 TOTP step-up 重构为**6 位数字操作密码**（支付密码式）——给「删机器」「发起分享」等高危动作
// 加一道本人二次确认，防误操作 + 防会话劫持（劫持者只有 kite 会话、不知操作密码）。因子 = argon2id 口令哈希
// （非 TOTP、非账号登录密码；kite 前端走 PKCE 够不着密码）。gating 在 relay 端、与 UA 无关 → 移动 / 微信内同强制。
//
// 复用 step-up 骨架里被验证过的两块：**内存短时效 grant 放行窗口**（verify 通过后一个 TTL 内有效的窗口，
// 不持久·重启重挑战可接受）+ **E6 失败锁定**（防爆破，见 lockout.go / requireOpPassword 调 recordAuthFailure）。
// 静态口令属「所知」单因素，**不扛等保三级双因素**（那落运维层堡垒机 / 云 MFA，别里程碑）。
type OpPassword struct {
	mu     sync.Mutex
	grants map[string]time.Time // actor → 放行窗口过期时刻
	// sessionGrants 是绑定到登录会话的放行窗口（key = actor + 会话标识）：发布这类“一次点击就改生产”的动作
	// 要求**这个会话**自己近期验证过，不借同账号别的会话的验证。
	sessionGrants map[string]time.Time
	ttl           time.Duration
	required      bool // 高危动作是否强制操作密码（dev 默认 false 便于本地）
	prod          bool // 生产模式（dev 逃生身份在非 prod 下豁免）
	repo          OpPasswordRepo
	now           func() time.Time
}

// newOpPassword 构建操作密码管理器。repo 非 nil（调用方兜底 mem）。
func newOpPassword(repo OpPasswordRepo, ttl time.Duration, required, prod bool) *OpPassword {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return &OpPassword{
		grants:        map[string]time.Time{},
		sessionGrants: map[string]time.Time{},
		ttl:           ttl,
		required:      required,
		prod:          prod,
		repo:          repo,
		now:           time.Now,
	}
}

// ── 放行窗口（grant，复用 step-up 骨架语义）───────────────────────────────────────

// Grant 给 actor 一个 ttl 内有效的放行窗口（设置 / 校验通过后调）。
func (o *OpPassword) Grant(actor string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.grants[actor] = o.now().Add(o.ttl)
}

// GrantSession 给 (actor, 会话) 一个 ttl 内有效的放行窗口。会话标识为空不授予（宁可让用户重验）。
func (o *OpPassword) GrantSession(actor, sessionKey string) {
	if sessionKey == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sessionGrants[actor+"\x00"+sessionKey] = o.now().Add(o.ttl)
}

// RequireSession 是绑定会话的守门：未开 required 或 dev 逃生放行；否则要求该会话在窗口内验证过。
func (o *OpPassword) RequireSession(actor, sessionKey string) bool {
	if !o.required {
		return true
	}
	if !o.prod && isDevEscapeActor(actor) {
		return true
	}
	if sessionKey == "" {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	key := actor + "\x00" + sessionKey
	exp, ok := o.sessionGrants[key]
	if !ok {
		return false
	}
	if o.now().After(exp) {
		delete(o.sessionGrants, key)
		return false
	}
	return true
}

// GrantedFresh 报告 actor 是否在窗口内已二次确认（未过期）。
func (o *OpPassword) GrantedFresh(actor string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	exp, ok := o.grants[actor]
	if !ok {
		return false
	}
	if o.now().After(exp) {
		delete(o.grants, actor)
		return false
	}
	return true
}

// FreshUntil 返回 actor 当前放行窗口过期时刻（无 / 已过期 → 零值）。
func (o *OpPassword) FreshUntil(actor string) time.Time {
	o.mu.Lock()
	defer o.mu.Unlock()
	exp, ok := o.grants[actor]
	if !ok || o.now().After(exp) {
		return time.Time{}
	}
	return exp
}

// Require 是高危动作守门（true = 放行）：未开 required → 放行；dev 逃生身份（非 prod 的 ""/"web"）→ 放行；
// 否则需 actor 在窗口内已 GrantedFresh。调用方（requireOpPassword）据 false 回 401 op_password_required。
func (o *OpPassword) Require(actor string) bool {
	if !o.required {
		return true
	}
	if !o.prod && isDevEscapeActor(actor) {
		return true
	}
	return o.GrantedFresh(actor)
}

// ── 操作密码设置 / 校验 ─────────────────────────────────────────────────────────

// ErrOpPasswordWeak 表示 PIN 不满足格式（须恰好 6 位数字）。
var ErrOpPasswordWeak = errors.New("kite: 操作密码须为 6 位数字")

// ErrOpPasswordNotSet 表示改密 / 校验时 actor 尚未设置操作密码。
var ErrOpPasswordNotSet = errors.New("kite: 尚未设置操作密码")

// HasPIN 报告 actor 是否已设置操作密码。
func (o *OpPassword) HasPIN(ctx context.Context, actor string) (bool, error) {
	_, ok, err := o.repo.Get(ctx, actor)
	return ok, err
}

// SetPIN 首次设置操作密码：校格式 → argon2id 哈希落库 → Grant(actor)
// （设置本身即证明本人 + 授予放行窗口，免设完立刻又要校一次即可执行触发的高危动作）。
// **仅首次设置无门**（无既有记录，鸡生蛋）；已设置要改须走 ChangePIN（验旧 / 短信重置），防会话劫持者覆盖。
func (o *OpPassword) SetPIN(ctx context.Context, actor, pin string) error {
	if !validPIN(pin) {
		return ErrOpPasswordWeak
	}
	if _, ok, err := o.repo.Get(ctx, actor); err != nil {
		return err
	} else if ok {
		// 已设置：不走 SetPIN 覆盖（防劫持者自助换 PIN 绕过）——调用方应引导 ChangePIN / 短信重置。
		return ErrOpPasswordReenrollDenied
	}
	hash, err := localauth.HashSecret(pin)
	if err != nil {
		return err
	}
	if err := o.repo.Save(ctx, OpPasswordRecord{AccountID: actor, PinHash: hash}); err != nil {
		return err
	}
	o.Grant(actor)
	return nil
}

// ErrOpPasswordReenrollDenied 表示已设置操作密码的 actor 尝试 SetPIN 覆盖被拒（须走 ChangePIN / 短信重置）。
var ErrOpPasswordReenrollDenied = errors.New("kite: 已设置操作密码，改密须验旧密码或短信重置")

// ChangePIN 改操作密码：先验旧 PIN（本人证明）→ 校新格式 → argon2id 哈希覆盖。旧密码错 → (false, nil)。
// 忘记旧密码走短信重置（另端点，增量 3），不经此。
func (o *OpPassword) ChangePIN(ctx context.Context, actor, oldPIN, newPIN string) (bool, error) {
	if !validPIN(newPIN) {
		return false, ErrOpPasswordWeak
	}
	rec, ok, err := o.repo.Get(ctx, actor)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, ErrOpPasswordNotSet
	}
	if !localauth.VerifySecret(rec.PinHash, oldPIN) {
		return false, nil // 旧密码不对
	}
	hash, err := localauth.HashSecret(newPIN)
	if err != nil {
		return false, err
	}
	if err := o.repo.Save(ctx, OpPasswordRecord{AccountID: actor, PinHash: hash}); err != nil {
		return false, err
	}
	o.Grant(actor)
	return true, nil
}

// ResetPIN 无条件设置新 PIN（短信重置成功后调，）：调用方须已完成短信码校验。
// 与 SetPIN 区别：允许覆盖既有记录（重置的语义就是覆盖），不查既有、不拒重登。
func (o *OpPassword) ResetPIN(ctx context.Context, actor, pin string) error {
	if !validPIN(pin) {
		return ErrOpPasswordWeak
	}
	hash, err := localauth.HashSecret(pin)
	if err != nil {
		return err
	}
	if err := o.repo.Save(ctx, OpPasswordRecord{AccountID: actor, PinHash: hash}); err != nil {
		return err
	}
	o.Grant(actor)
	return nil
}

// VerifyPIN 校验操作密码 → 成功 Grant(actor) 返回 true。未设置 → (false, ErrOpPasswordNotSet)。
// 防爆破靠调用方（postOpPwVerify）的 E6 失败锁定（lockedActor / recordAuthFailure，按 actor 计不按 IP），本函数只判对错。
func (o *OpPassword) VerifyPIN(ctx context.Context, actor, pin string) (bool, error) {
	rec, ok, err := o.repo.Get(ctx, actor)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, ErrOpPasswordNotSet
	}
	if !localauth.VerifySecret(rec.PinHash, pin) {
		return false, nil
	}
	o.Grant(actor)
	return true, nil
}

// validPIN 判 PIN 是否恰好 6 位 ASCII 数字（支付密码式；防「所知」因子过弱由 E6 锁定 + 短窗兜）。
func validPIN(pin string) bool {
	if len(pin) != 6 {
		return false
	}
	for i := 0; i < len(pin); i++ {
		if pin[i] < '0' || pin[i] > '9' {
			return false
		}
	}
	return true
}
