package relay

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/relay/localauth"
)

const soloAudience = "kite-solo-web"
const soloIssuer = "kite-solo"

type soloPlugin struct {
	host         ext.Host
	db           *sql.DB
	lockout      ext.LoginLockout
	operationPIN ext.OperationPINReset
	store        *soloStore
	signer       localauth.Signer
	setupDigest  string
	localLog     io.Writer
	keyPath      string
}

func (*soloPlugin) Name() string     { return "solo" }
func (*soloPlugin) SSHServers() bool { return true }
func (p *soloPlugin) Configure(getenv func(string) string) error {
	p.keyPath = getenv("KITE_RELAY_SOLO_SIGNING_KEY_FILE")
	return nil
}
func (*soloPlugin) Migrations() (string, fs.FS) {
	return "solo", embeddedMigrationSet([]string{"0320_solo_auth.sql"})
}
func (*soloPlugin) TablePolicies() []ext.TablePolicy {
	return []ext.TablePolicy{
		{Name: "solo_admin", Class: "direct", Home: "solo", Reason: "secret", Note: "Administrator password hash and credential version", Retention: "Lifetime of the deployment"},
		{Name: "solo_sessions", Class: "direct", Home: "solo", Reason: "secret", Note: "Session digest and credential version", Retention: "Deleted on logout, expired sessions pruned on login"},
	}
}
func (p *soloPlugin) Start(ctx context.Context, h ext.Host) error {
	db := p.db
	if h.Runtime().Env().Prod && db == nil {
		return errors.New("solo production requires MySQL")
	}
	store, err := newSoloStore(ctx, db)
	if err != nil {
		return err
	}
	p.store = store
	admin, err := store.read(ctx)
	if err != nil {
		return err
	}
	key, err := p.signingKey(db != nil)
	if err != nil {
		return err
	}
	p.signer = localauth.Signer{Key: key, Issuer: soloIssuer, Audience: soloAudience}
	log := p.localLog
	if log == nil {
		log = os.Stderr
	}
	if admin.hash == "" {
		code := ids.RandomHex(16)
		p.setupDigest = digest.SHA256Hex(code)
		params := agenttext.P{"code": code}
		if _, err = fmt.Fprintf(log, "%s\n%s\n", agenttext.T(agenttext.ZH, "solo.setup_code", params), agenttext.T(agenttext.EN, "solo.setup_code", params)); err != nil {
			return err
		}
	}
	if db == nil {
		if _, err = fmt.Fprintf(log, "%s\n%s\n", agenttext.T(agenttext.ZH, "solo.no_database", nil), agenttext.T(agenttext.EN, "solo.no_database", nil)); err != nil {
			return err
		}
	}
	h.Identity().InstallLocalAdmin(admin.actor, p, map[string]string{"KITE_DAEMON_EDITION": "solo"})
	return nil
}

func (p *soloPlugin) signingKey(persistent bool) (ed25519.PrivateKey, error) {
	path := p.keyPath
	if persistent && path == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return nil, err
		}
		path = filepath.Join(dir, "kite-relay", "solo-signing-key.pem")
	}
	if path != "" {
		if _, err := os.Stat(path); err == nil {
			return localauth.LoadSigningKey(path, "solo signing key")
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return nil, err
		}
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	if path != "" {
		if err = localauth.WriteSigningKey(path, key); errors.Is(err, fs.ErrExist) {
			return localauth.LoadSigningKey(path, "solo signing key")
		} else if err != nil {
			return nil, err
		}
	}
	return key, nil
}

func (*soloPlugin) Enabled() bool          { return true }
func (*soloPlugin) Caps() ext.IdentityCaps { return ext.IdentityCaps{} }

func (p *soloPlugin) VerifyIdentity(ctx context.Context, raw string) (ext.Principal, error) {
	claims, err := localauth.VerifyAccess(p.signer.Key.Public().(ed25519.PublicKey), soloIssuer, soloAudience, raw)
	if errors.Is(err, ext.ErrTokenExpired) {
		return ext.Principal{}, ext.ErrWebTokenExpired
	}
	if err != nil {
		return ext.Principal{}, ext.ErrWebTokenInvalid
	}
	actor, _, err := p.store.session(ctx, claims.SessionID)
	if err != nil {
		if errors.Is(err, ext.ErrWebTokenInvalid) || errors.Is(err, ext.ErrWebTokenExpired) {
			return ext.Principal{}, err
		}
		return ext.Principal{}, ErrAuthUnavailable
	}
	if actor != claims.Subject {
		return ext.Principal{}, ext.ErrWebTokenInvalid
	}
	return ext.Principal{Actor: actor, Kind: ext.CredentialWeb, SessionKey: claims.SessionID, ExpiresAt: claims.ExpiresAt}, nil
}

func (p *soloPlugin) MountRoutes(r ext.Router, mw ext.Middleware) {
	web := r.Group("/v1", mw.Chain(ext.ChainWeb)...)
	p.host.Containers().MountInstallCodeRoutes(r, web)
	p.mountLegacyView(web)
	web.POST("/auth/op-password/reset/password", mw.DenyDemo("op_password.reset"), p.resetPIN)
}
