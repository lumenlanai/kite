package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/wire"
)

// ui_prefs.go —— 账号的「使用方式」偏好（段二 S2-5）：极客模式（原样终端）/ 对话模式（对话视图）。
//
// 服务端权威、账号级：换设备、换浏览器看到同一个选择。网页（GET / PUT /v1/me/ui-prefs）与智能体
// （get_ui_preferences / set_ui_preferences）操作同一份状态、同一个写入点 writeUIPrefs。
// 这是普通的、随时能改回来的显示设置：智能体替用户切换不需要确认票，但留下「是谁改的」，界面据此提示
// 「已切到对话模式（由智能体设置）」。
//
// 并发与重放：写入带 expectedRevision 做 CAS（读到之后别处改过 → ui_prefs_conflict，回当前值、不覆盖）；
// 带幂等键，同键重放回当前值、不再写第二遍。

const (
	uiModeGeek = "geek"
	uiModeEasy = "easy"

	errUIPrefsConflict      = "ui_prefs_conflict"
	errUIPrefsLocaleInvalid = "ui_prefs_locale_invalid"

	uiPrefsByUser  = "user"
	uiPrefsByAgent = "agent"
)

func validUIMode(m string) bool { return m == uiModeGeek || m == uiModeEasy }

// validLocale：账号语言只认 zh / en。
func validLocale(l string) bool { return l == "zh" || l == "en" }

// uiPrefsPatch 是一次写入要改的那几项：nil = 这一项不动。
// 网页与智能体都只带自己要改的项。
type uiPrefsPatch struct {
	UIMode       *string
	Locale       *string
	Focus        *string
	CreateRunOn  *string
	CreateOwnAsk *string
	AppNav       *wire.AppNavPrefs
}

// uiPrefs 是一个账号的偏好。UIMode=nil（JSON null）= 还没选过，Revision=0 = 从没写过。
// Locale=nil（JSON null）= 还没选过语言，按 zh 读。
type uiPrefs struct {
	UIMode       *string           `json:"uiMode"`
	Locale       *string           `json:"locale"`
	Focus        *string           `json:"focus"`
	CreateRunOn  *string           `json:"createRunOn"`
	CreateOwnAsk *string           `json:"createOwnAsk"`
	AppNav       *wire.AppNavPrefs `json:"appNav"`
	Revision     uint64            `json:"revision"`
	// SetBy：最近一次写入是 "user"（网页）还是 "agent"（智能体）；没写过为空串。
	SetBy        string    `json:"setBy"`
	UpdatedAt    time.Time `json:"updatedAt,omitzero"`
	updatedBy    string
	lastWriteKey string
}

func uiPrefsConflictError(current uint64) error {
	return hintedError{code: errUIPrefsConflict, hint: "使用方式在你读取之后被改过（现在是第 " + strconv.FormatUint(current, 10) + " 版）。重新用 get_ui_preferences 读一遍，基于最新的再改。"}
}

// uiPrefsSetBy 把 updated_by（'user:<账号>' / 'agent:<凭据>'）收成对外的两个取值。
func uiPrefsSetBy(updatedBy string) string {
	switch {
	case strings.HasPrefix(updatedBy, uiPrefsByAgent+":"):
		return uiPrefsByAgent
	case strings.HasPrefix(updatedBy, uiPrefsByUser+":"):
		return uiPrefsByUser
	}
	return ""
}

// uiPrefsStore 有库用库，没库（dev / 单测）用内存。
type uiPrefsStore struct {
	mu            sync.Mutex
	m             map[string]uiPrefs
	db            *sql.DB
	cacheOnce     sync.Once
	cacheRegistry *cache.Registry
	cached        *cache.Entity[string, uiPrefs]
}

var errUIPrefsRevision = errors.New(errUIPrefsConflict)

func (s *uiPrefsStore) get(ctx context.Context, owner string) (uiPrefs, error) {
	if s == nil {
		return uiPrefs{}, errors.New("request_unavailable")
	}
	if s.cacheRegistry == nil {
		return s.load(ctx, owner)
	}
	s.initCache()
	v, _, e := s.cached.Get(ctx, owner)
	return v, e
}
func (s *uiPrefsStore) initCache() {
	s.cacheOnce.Do(func() {
		s.cached = cache.NewEntity(s.cacheRegistry, cache.EntitySpec[string, uiPrefs]{Name: "creator-ui-prefs", Table: "account_ui_prefs", Owner: func(owner string) string { return owner }, MaxEntries: 4096, TTL: 30 * time.Second, NegativeTTL: time.Second, Load: func(ctx context.Context, owner string) (uiPrefs, bool, error) {
			v, e := s.load(ctx, owner)
			return v, true, e
		}})
	})
}
func (s *uiPrefsStore) load(ctx context.Context, owner string) (uiPrefs, error) {
	if s == nil {
		return uiPrefs{}, errors.New("request_unavailable")
	}
	if s.db != nil {
		var (
			p      uiPrefs
			mode   sql.NullString
			locale sql.NullString
			focus  sql.NullString
			runOn  sql.NullString
			ownAsk sql.NullString
			appNav []byte
		)
		err := s.db.QueryRowContext(ctx, `SELECT ui_mode, locale, focus, create_run_on, create_own_ask, revision, last_write_key, updated_by, updated_at, app_nav FROM account_ui_prefs WHERE owner=?`, owner).
			Scan(&mode, &locale, &focus, &runOn, &ownAsk, &p.Revision, &p.lastWriteKey, &p.updatedBy, &p.UpdatedAt, &appNav)
		if errors.Is(err, sql.ErrNoRows) {
			return uiPrefs{}, nil
		}
		if err != nil {
			return uiPrefs{}, err
		}
		if mode.Valid {
			m := mode.String
			p.UIMode = &m
		}
		if locale.Valid {
			l := locale.String
			p.Locale = &l
		}
		if focus.Valid {
			f := focus.String
			p.Focus = &f
		}
		if runOn.Valid {
			p.CreateRunOn = &runOn.String
		}
		if ownAsk.Valid {
			p.CreateOwnAsk = &ownAsk.String
		}
		if len(appNav) > 0 {
			var nav wire.AppNavPrefs
			if json.Unmarshal(appNav, &nav) == nil {
				p.AppNav = &nav
			}
		}
		p.UpdatedAt, p.SetBy = p.UpdatedAt.UTC(), uiPrefsSetBy(p.updatedBy)
		return p, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[owner], nil
}

// put 在 expected 仍是当前版本时写入 next（Revision = expected+1）；否则 errUIPrefsRevision。
func (s *uiPrefsStore) put(ctx context.Context, owner string, expected uint64, next uiPrefs) error {
	if s != nil && s.cached != nil {
		return s.cached.Write(ctx, owner, func(ctx context.Context) error { return s.putUncached(ctx, owner, expected, next) })
	}
	return s.putUncached(ctx, owner, expected, next)
}
func (s *uiPrefsStore) putUncached(ctx context.Context, owner string, expected uint64, next uiPrefs) error {
	if s == nil {
		return errors.New("request_unavailable")
	}
	if s.db != nil {
		var (
			res sql.Result
			err error
		)
		appNav := []byte(nil)
		if next.AppNav != nil {
			appNav, _ = json.Marshal(next.AppNav)
		}
		if expected == 0 {
			res, err = s.db.ExecContext(ctx, `INSERT INTO account_ui_prefs(owner, ui_mode, locale, focus, create_run_on, create_own_ask, revision, last_write_key, updated_by, updated_at, app_nav) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
				owner, next.UIMode, next.Locale, next.Focus, next.CreateRunOn, next.CreateOwnAsk, next.Revision, next.lastWriteKey, next.updatedBy, next.UpdatedAt, appNav)
			var me *mysql.MySQLError
			if errors.As(err, &me) && me.Number == 1062 {
				return errUIPrefsRevision
			}
		} else {
			res, err = s.db.ExecContext(ctx, `UPDATE account_ui_prefs SET ui_mode=?, locale=?, focus=?, create_run_on=?, create_own_ask=?, revision=?, last_write_key=?, updated_by=?, updated_at=?, app_nav=? WHERE owner=? AND revision=?`,
				next.UIMode, next.Locale, next.Focus, next.CreateRunOn, next.CreateOwnAsk, next.Revision, next.lastWriteKey, next.updatedBy, next.UpdatedAt, appNav, owner, expected)
		}
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errUIPrefsRevision
		}
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]uiPrefs{}
	}
	if s.m[owner].Revision != expected {
		return errUIPrefsRevision
	}
	s.m[owner] = next
	return nil
}

// writeUIPrefs 校验、比版本、落库。by 形如 "user:<账号>" / "agent:<凭据>"；writeKey 记进 last_write_key 供重放判断。
// replayed=true：这个键就是上一次写入用的键，直接回当前值，什么都没再写。
func (a *App) writeUIPrefs(ctx context.Context, owner, by string, expected uint64, patch uiPrefsPatch, writeKey string) (cur uiPrefs, replayed bool, err error) {
	if a.uiPrefs == nil {
		return uiPrefs{}, false, errors.New("request_unavailable")
	}
	if strings.TrimSpace(writeKey) == "" {
		return uiPrefs{}, false, errors.New("invalid_arguments")
	}
	if patch.UIMode == nil && patch.Locale == nil && patch.Focus == nil && patch.CreateRunOn == nil && patch.CreateOwnAsk == nil && patch.AppNav == nil {
		return uiPrefs{}, false, errors.New("invalid_arguments")
	}
	if patch.AppNav != nil {
		if err := validateAppNavPrefs(*patch.AppNav); err != nil {
			return uiPrefs{}, false, err
		}
	}
	if patch.Focus != nil && *patch.Focus != "developer" && *patch.Focus != "creator" {
		return uiPrefs{}, false, errors.New("invalid_arguments")
	}
	if patch.UIMode != nil && !validUIMode(*patch.UIMode) {
		return uiPrefs{}, false, errors.New("invalid_arguments")
	}
	if patch.Locale != nil && !validLocale(*patch.Locale) {
		return uiPrefs{}, false, hintedError{code: errUIPrefsLocaleInvalid, hint: "不支持这个语言，请从列表里选择。"}
	}
	if patch.CreateOwnAsk != nil && *patch.CreateOwnAsk != "yes" && *patch.CreateOwnAsk != "later" {
		return cur, false, errors.New("ui_prefs_invalid")
	}
	if patch.CreateRunOn != nil && *patch.CreateRunOn != "cloud" && !a.ecoSources().CreatorOwnsMachine(owner, *patch.CreateRunOn) {
		return cur, false, errors.New("ui_prefs_invalid")
	}
	cur, err = a.uiPrefs.get(ctx, owner)
	if err != nil {
		return uiPrefs{}, false, errors.New("request_unavailable")
	}
	if cur.lastWriteKey == writeKey {
		return cur, true, nil
	}
	if cur.Revision != expected {
		return cur, false, uiPrefsConflictError(cur.Revision)
	}
	// 已经就是这个值：不加版本、不改「是谁设的」，免得智能体重复设同一个值时界面又弹一次提示。
	// 只带一项时另一项原样保留；两项都带时按补丁一起写。
	if uiPrefsSameValue(cur.UIMode, patch.UIMode) && uiPrefsSameValue(cur.Locale, patch.Locale) &&
		uiPrefsSameValue(cur.Focus, patch.Focus) && uiPrefsSameValue(cur.CreateRunOn, patch.CreateRunOn) &&
		uiPrefsSameValue(cur.CreateOwnAsk, patch.CreateOwnAsk) && uiPrefsSameAppNav(cur.AppNav, patch.AppNav) {
		return cur, false, nil
	}
	next := cur
	if patch.CreateRunOn != nil {
		v := *patch.CreateRunOn
		next.CreateRunOn = &v
	}
	if patch.CreateOwnAsk != nil {
		v := *patch.CreateOwnAsk
		next.CreateOwnAsk = &v
	}
	next.Revision = expected + 1
	next.UpdatedAt = time.Now().UTC()
	next.updatedBy = by
	next.lastWriteKey = writeKey
	next.SetBy = uiPrefsSetBy(by)
	if patch.UIMode != nil {
		mode := *patch.UIMode
		next.UIMode = &mode
	}
	if patch.Locale != nil {
		locale := *patch.Locale
		next.Locale = &locale
	}
	if patch.Focus != nil {
		focus := *patch.Focus
		next.Focus = &focus
	}
	if patch.AppNav != nil {
		nav := *patch.AppNav
		nav.Order = append([]string{}, nav.Order...)
		nav.Hidden = append([]string{}, nav.Hidden...)
		next.AppNav = &nav
	}
	next.AppNav = nil
	if err := a.uiPrefs.put(ctx, owner, expected, next); err != nil {
		if errors.Is(err, errUIPrefsRevision) {
			latest, _ := a.uiPrefs.get(ctx, owner)
			return latest, false, uiPrefsConflictError(latest.Revision)
		}
		return uiPrefs{}, false, errors.New("request_unavailable")
	}
	if a.log != nil {
		a.log.Info("relay: ui prefs changed", zap.String("owner", owner), zap.String("by", by), zap.Uint64("revision", next.Revision), zap.String("mode", uiPrefsValue(next.UIMode)), zap.String("locale", uiPrefsValue(next.Locale)))
	}
	return next, false, nil
}

// uiPrefsSameValue：这一项要么这次不改（next=nil），要么现值就是它。
func uiPrefsSameValue(cur, next *string) bool {
	if next == nil {
		return true
	}
	return cur != nil && *cur == *next
}

func uiPrefsSameAppNav(cur, next *wire.AppNavPrefs) bool {
	if next == nil {
		return true
	}
	if cur == nil {
		return false
	}
	left, _ := json.Marshal(cur)
	right, _ := json.Marshal(next)
	return string(left) == string(right)
}

func validPluginPrefName(name string) bool {
	if len(name) < 2 || len(name) > 40 || name[0] < 'a' || name[0] > 'z' {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

func validateAppNavPrefs(nav wire.AppNavPrefs) error {
	if len(nav.Order) > 64 || len(nav.Hidden) > 64 {
		return errors.New("invalid_arguments")
	}
	for _, name := range append(append([]string(nil), nav.Order...), nav.Hidden...) {
		if !validPluginPrefName(name) {
			return errors.New("invalid_arguments")
		}
	}
	if nav.Home != "" && !validPluginPrefName(nav.Home) {
		return errors.New("invalid_arguments")
	}
	return nil
}

func uiPrefsValue(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

// sessionLocaleResolver 是 SessionStore 的语言读取器：一个对话新建时取账号当前值记下来。
// 只读 ui_prefs，不碰 SessionStore 的任何方法，也不持它的锁；读不到返回 ""（按 zh 读，与改动前一致）。
func (a *App) sessionLocaleResolver(owner string) string {
	return a.accountLocaleSetting(context.Background(), owner)
}

func (a *App) accountLocaleSetting(ctx context.Context, owner string) string {
	if a.uiPrefs == nil || owner == "" {
		return ""
	}
	p, err := a.uiPrefs.get(ctx, owner)
	if err != nil || p.Locale == nil {
		return ""
	}
	return *p.Locale
}

// accountAgentLocale 是账号当前的语言。一次性无人值守调用在发出时取一次。
// 账号没设语言时用部署的默认语言。
func (a *App) accountAgentLocale(owner string) agenttext.Locale {
	return a.accountAgentLocaleCtx(context.Background(), owner)
}

// accountAgentLocaleCtx 同 accountAgentLocale；ctx 到期读不到账号设置时按部署的默认语言。
func (a *App) accountAgentLocaleCtx(ctx context.Context, owner string) agenttext.Locale {
	locale := a.accountLocaleSetting(ctx, owner)
	if locale == "" && a.hasTeamPolicy() && a.cfg.deployment != nil {
		return teamDeploymentLocale(a.cfg.deployment.DefaultLocale())
	}
	if locale == "" {
		return teamDeploymentLocale(a.cfg.DefaultLocale)
	}
	return agenttext.Normalize(locale)
}

// teamDeploymentLocale 把部署写的语言标签（zh-CN、en-US、en…）收成目录认得的值；认不出按中文。
func teamDeploymentLocale(tag string) agenttext.Locale {
	primary, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(tag)), "-")
	primary, _, _ = strings.Cut(primary, "_")
	if primary == string(agenttext.EN) {
		return agenttext.EN
	}
	return agenttext.ZH
}

// agentLocaleOf 是送进某个对话的文字该用的语言：那个对话开始时记下的值。
// 对话未保存语言时使用部署的默认语言。
func (a *App) agentLocaleOf(sessionID string) agenttext.Locale {
	if sessionID == "" {
		return teamDeploymentLocale(a.cfg.DefaultLocale)
	}
	if s, ok := a.sessions.Get(sessionID); ok && validLocale(s.AgentLocale) {
		return agenttext.Normalize(s.AgentLocale)
	}
	return teamDeploymentLocale(a.cfg.DefaultLocale)
}

// ── 网页（用户本人）──────────────────────────────────────────────────────────

func (a *App) getUIPrefs(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	p, err := a.uiPrefs.get(c.Request.Context(), actor)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, p)
}

func (a *App) putUIPrefs(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if !a.requireHumanAction(c, "human_identity_required") {
		return
	}
	var req struct {
		ExpectedRevision *uint64           `json:"expectedRevision"`
		UIMode           *string           `json:"uiMode"`
		Locale           *string           `json:"locale"`
		Focus            *string           `json:"focus"`
		CreateRunOn      *string           `json:"createRunOn"`
		CreateOwnAsk     *string           `json:"createOwnAsk"`
		AppNav           *wire.AppNavPrefs `json:"appNav"`
		IdempotencyKey   string            `json:"idempotencyKey"`
	}
	if decodeStrictJSONBody(c, 32<<10, &req) != nil || req.ExpectedRevision == nil || strings.TrimSpace(req.IdempotencyKey) == "" || len(req.IdempotencyKey) > 120 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	p, _, err := a.writeUIPrefs(c.Request.Context(), actor, uiPrefsByUser+":"+actor, *req.ExpectedRevision, uiPrefsPatch{UIMode: req.UIMode, Locale: req.Locale, Focus: req.Focus, CreateRunOn: req.CreateRunOn, CreateOwnAsk: req.CreateOwnAsk, AppNav: req.AppNav}, "web:"+req.IdempotencyKey)
	if err != nil {
		switch code := a.dossierErrorCode(err); code {
		case errUIPrefsConflict:
			c.JSON(http.StatusConflict, gin.H{"error": errUIPrefsConflict, "current": p})
		case "request_unavailable":
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": code})
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": code})
		}
		return
	}
	c.JSON(http.StatusOK, p)
}

// ── 智能体 ───────────────────────────────────────────────────────────────────

func (a *App) agentGetUIPreferences(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p struct{}
	if jsonx.DecodeStrict(raw, &p) != nil {
		return nil, errors.New("invalid_arguments")
	}
	cur, err := a.uiPrefs.get(ctx, c.Owner)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	return cur, nil
}

// agentSetUIPreferences：替用户切换使用方式。普通设置，直接写；同一个 idempotencyKey 重放回当前值。
func (a *App) agentSetUIPreferences(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p struct {
		ExpectedRevision *uint64           `json:"expectedRevision"`
		UIMode           *string           `json:"uiMode"`
		Locale           *string           `json:"locale"`
		Focus            *string           `json:"focus"`
		CreateRunOn      *string           `json:"createRunOn"`
		CreateOwnAsk     *string           `json:"createOwnAsk"`
		AppNav           *wire.AppNavPrefs `json:"appNav"`
		IdempotencyKey   string            `json:"idempotencyKey"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil || p.ExpectedRevision == nil || strings.TrimSpace(p.IdempotencyKey) == "" || len(p.IdempotencyKey) > 120 {
		return nil, errors.New("invalid_arguments")
	}
	caller := callerSessionOf(c)
	if caller == "" {
		caller = "cred:" + c.ID
	}
	cur, replayed, err := a.writeUIPrefs(ctx, c.Owner, uiPrefsByAgent+":"+c.ID, *p.ExpectedRevision, uiPrefsPatch{UIMode: p.UIMode, Locale: p.Locale, Focus: p.Focus, CreateRunOn: p.CreateRunOn, CreateOwnAsk: p.CreateOwnAsk, AppNav: p.AppNav}, textx.TruncRunes(caller+":"+p.IdempotencyKey, 191))
	if err != nil {
		return nil, err
	}
	out := map[string]any{"status": "updated", "preferences": cur}
	if replayed {
		out["replayed"] = true
	}
	return out, nil
}
