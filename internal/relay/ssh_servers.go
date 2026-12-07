package relay

import (
	"context"
	"database/sql"
	"encoding/base64"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

type sshAPIError string

func (e sshAPIError) Error() string { return string(e) }

const (
	errSSHServerNotFound  = sshAPIError("ssh_server_not_found")
	errSSHManage          = sshAPIError("ssh_manage_not_granted")
	errSSHVersion         = sshAPIError("version_conflict")
	errSSHUnavailable     = sshAPIError("feature_unavailable")
	errSSHInvalid         = sshAPIError("invalid_arguments")
	errSSHScopeImmutable  = sshAPIError("ssh_scope_immutable")
	errSSHHostUnverified  = sshAPIError("ssh_host_key_unverified")
	errSSHPasswordShort   = sshAPIError("ssh_password_too_short")
	errSSHKeyInvalid      = sshAPIError("ssh_key_invalid")
	errSSHPassphraseWrong = sshAPIError("ssh_key_passphrase_wrong")
)

func (a *App) sshAccessFor(ctx context.Context, actor string, s sshServerRecord) (wire.SSHServerAccess, error) {
	if actor == "" || s.State == "deleted" {
		return wire.SSHServerAccess{}, nil
	}
	if a.hasTeamPolicy() && !a.teamPolicy().TeamMemberActive(ctx, actor) {
		return wire.SSHServerAccess{}, nil
	}
	if s.Scope.Kind == "personal" {
		owner := s.ScopeID == actor
		return wire.SSHServerAccess{Manage: owner, Terminal: owner, Delegate: owner}, nil
	}
	policy, ok := installedOperation[ext.SSHServerPolicy](a.plugins)
	if !ok {
		return wire.SSHServerAccess{}, nil
	}
	return policy.Access(ctx, actor, ext.SSHServer{ID: s.ServerID, Scope: s.Scope,
		CreatedBy: s.CreatedBy, State: s.State, Version: s.Version})
}

func validSSHDestination(name, host, username string, port int) bool {
	if !validSSHString(name, 191) || !validSSHString(username, 191) || port < 1 || port > 65535 {
		return false
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Zone() == ""
	}
	if len(host) == 0 || len(host) > 253 || strings.Contains(host, ":") {
		return false
	}
	for _, label := range strings.Split(strings.TrimSuffix(host, "."), ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}

func validSSHString(s string, max int) bool {
	return s != "" && utf8.ValidString(s) && utf8.RuneCountInString(s) <= max && strings.IndexFunc(s, unicode.IsControl) < 0
}

func validSSHFingerprint(fp string) bool {
	value, ok := strings.CutPrefix(fp, "SHA256:")
	if !ok {
		return false
	}
	decoded, err := base64.RawStdEncoding.Strict().DecodeString(value)
	return err == nil && len(decoded) == 32
}

func validSSHAuthMethod(v string) bool { return v == "password" || v == "key" }

func (a *App) createSSHServer(ctx context.Context, actor string, req wire.SSHServerCreateRequest) (wire.SSHServerView, error) {
	if a.sshDB == nil {
		return wire.SSHServerView{}, errSSHUnavailable
	}
	req.Name, req.Host, req.Username = strings.TrimSpace(req.Name), strings.TrimSpace(req.Host), strings.TrimSpace(req.Username)
	if req.Port == 0 {
		req.Port = 22
	}
	if !validSSHDestination(req.Name, req.Host, req.Username, req.Port) || !validSSHAuthMethod(req.AuthMethod) ||
		req.IdempotencyKey == "" || len(req.IdempotencyKey) > 160 ||
		strings.IndexFunc(req.IdempotencyKey, func(r rune) bool { return r < 33 || r > 126 }) >= 0 ||
		req.HostKeyFingerprint != "" && !validSSHFingerprint(req.HostKeyFingerprint) {
		return wire.SSHServerView{}, errSSHInvalid
	}
	var scopeID string
	switch req.Scope.Kind {
	case "personal":
		if req.Scope.TeamID != "" {
			return wire.SSHServerView{}, errSSHInvalid
		}
		scopeID = actor
	case "team", "org":
		if req.Scope.Kind == "team" && !validSSHString(req.Scope.TeamID, 191) || req.Scope.Kind == "org" && req.Scope.TeamID != "" {
			return wire.SSHServerView{}, errSSHInvalid
		}
		policy, ok := installedOperation[ext.SSHServerPolicy](a.plugins)
		if !ok {
			return wire.SSHServerView{}, errSSHManage
		}
		allowed, err := policy.CanCreate(ctx, actor, req.Scope)
		if err != nil {
			return wire.SSHServerView{}, err
		}
		if !allowed {
			return wire.SSHServerView{}, errSSHManage
		}
		scopeID = req.Scope.TeamID
	default:
		return wire.SSHServerView{}, errSSHInvalid
	}
	s, serverID, err := a.insertSSHServer(ctx, actor, scopeID, req)
	if err != nil {
		return wire.SSHServerView{}, err
	}
	if s.State == "deleted" {
		return wire.SSHServerView{}, errSSHServerNotFound
	}
	s.Access, err = a.sshAccessFor(ctx, actor, s)
	if err != nil {
		return wire.SSHServerView{}, err
	}
	if !s.Access.Manage && !s.Access.Terminal && !s.Access.Delegate {
		return wire.SSHServerView{}, errSSHServerNotFound
	}
	if s.ServerID == serverID {
		a.audit.Log(AuditEntry{Kind: ext.AuditSSHServerCreate, Actor: actor, Target: s.ServerID, Result: "ok"})
	}
	return s.SSHServerView, nil
}

func (a *App) updateSSHServer(ctx context.Context, actor, id string, req wire.SSHServerUpdateRequest) (sshServerRecord, bool, error) {
	var retargeted bool
	s, err := a.sshUpdate(ctx, actor, id, req.ExpectedVersion, func(tx *sql.Tx, s *sshServerRecord, now int64) error {
		oldTarget := net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
		oldUser := s.Username
		if req.Name != nil {
			s.Name = strings.TrimSpace(*req.Name)
		}
		if req.Host != nil {
			s.Host = strings.TrimSpace(*req.Host)
		}
		if req.Port != nil {
			s.Port = *req.Port
		}
		if req.Username != nil {
			s.Username = strings.TrimSpace(*req.Username)
		}
		if !validSSHDestination(s.Name, s.Host, s.Username, s.Port) {
			return errSSHInvalid
		}
		retargeted = oldTarget != net.JoinHostPort(s.Host, strconv.Itoa(s.Port)) || oldUser != s.Username
		if !retargeted {
			return nil
		}
		s.HostKey = wire.SSHHostKeyView{State: "unverified"}
		return retireSSHCredential(ctx, tx, s, now)
	})
	return s, retargeted, err
}

func (a *App) trustSSHHost(ctx context.Context, actor, id string, req wire.SSHServerHostKeyRequest) (sshServerRecord, error) {
	return a.sshUpdate(ctx, actor, id, req.ExpectedVersion, func(_ *sql.Tx, s *sshServerRecord, _ int64) error {
		if req.Algorithm == "" || !validSSHFingerprint(req.Fingerprint) ||
			s.HostKey.PendingAlgorithm != req.Algorithm || s.HostKey.PendingFingerprint != req.Fingerprint {
			return errSSHHostUnverified
		}
		s.HostKey = wire.SSHHostKeyView{State: "trusted", Algorithm: req.Algorithm, Fingerprint: req.Fingerprint}
		return nil
	})
}

func (a *App) setSSHServerState(ctx context.Context, actor, id string, expected uint64, state string) (sshServerRecord, error) {
	return a.sshUpdate(ctx, actor, id, expected, func(tx *sql.Tx, s *sshServerRecord, now int64) error {
		s.State = state
		if state == "deleted" {
			return retireSSHCredential(ctx, tx, s, now)
		}
		return nil
	})
}
