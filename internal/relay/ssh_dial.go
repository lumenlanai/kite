package relay

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/lib/dialpolicy"
	"github.com/lumenlanai/kite/wire"
)

const sshHandshakeTimeout = 10 * time.Second

type sshDialFailure struct {
	code  string
	facts *wire.SSHHostKeyFacts
}

func (e *sshDialFailure) Error() string { return e.code }

type sshOpenConnection struct {
	client *ssh.Client
	pool   *secretmem.Pool
	guard  *secretguard.Guard
}

func (c *sshOpenConnection) release() {
	if c.client != nil {
		_ = c.client.Close()
	}
	if c.guard != nil {
		c.guard.Close()
	}
	if c.pool != nil {
		_ = c.pool.Close()
	}
}

func (a *App) sshHostKeyCallback(ctx context.Context, s sshServerRecord, key ssh.PublicKey) error {
	fp := ssh.FingerprintSHA256(key)
	algorithm := key.Type()
	if fp == s.HostKey.Fingerprint {
		if s.HostKey.Algorithm == "" {
			return a.recordSSHHostIdentity(ctx, s, algorithm, fp, true)
		}
		if s.HostKey.Algorithm == algorithm {
			return nil
		}
	}
	facts := &wire.SSHHostKeyFacts{Algorithm: algorithm, Fingerprint: fp, TrustedFingerprint: s.HostKey.Fingerprint}
	code := "ssh_host_key_unverified"
	if s.HostKey.State == "trusted" && s.HostKey.Algorithm != "" {
		code = "ssh_host_key_changed"
		facts.TrustedAlgorithm = s.HostKey.Algorithm
	}
	if err := a.recordSSHHostIdentity(ctx, s, algorithm, fp, false); err != nil {
		return err
	}
	return &sshDialFailure{code: code, facts: facts}
}

// RSA SHA-2 negotiation uses the same public-key wire format and fingerprint
// for both signature algorithms. No SHA-1 RSA authentication is offered.
func sshPinnedHostAlgorithms(keyType string) []string {
	if keyType == ssh.KeyAlgoRSA {
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}
	}
	if keyType != "" {
		return []string{keyType}
	}
	return nil
}

func (a *App) loadSSHCredential(ctx context.Context, s sshServerRecord, sessionID string, opened *sshOpenConnection) (*secretmem.Buf, error) {
	if s.CredentialID == "" || s.Credential == nil {
		return nil, &sshDialFailure{code: "ssh_credential_missing"}
	}
	sealed, err := a.readSSHCredentialSeal(ctx, s)
	if err != nil {
		return nil, err
	}
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return nil, err
	}
	defer clear(key[:])
	pool, err := secretmem.New(secretmem.DaemonPoolSize)
	if err != nil {
		return nil, err
	}
	opened.pool = pool
	opened.guard, err = secretguard.New(secretguard.Options{Pool: pool, Key: key[:]})
	if err != nil {
		return nil, err
	}
	body, ok := a.box.OpenBoundInPool(sealed, sshCredentialAAD(s.CredentialID, s.ServerID, s.Credential.Rev), pool)
	if !ok {
		return nil, &sshDialFailure{code: "ssh_credential_missing"}
	}
	if s.AuthMethod == "password" {
		if _, err := opened.guard.AddOwned(sessionID, "password", body); err != nil {
			body.Free()
			return nil, err
		}
	} else {
		privateKey, passphrase := splitSSHKey(body.Bytes())
		if _, err := opened.guard.Add(sessionID, "private_key", privateKey); err != nil {
			body.Free()
			return nil, err
		}
		if len(passphrase) >= 8 {
			if _, err := opened.guard.Add(sessionID, "passphrase", passphrase); err != nil {
				body.Free()
				return nil, err
			}
		}
	}
	return body, nil
}

func (a *App) connectSSH(ctx context.Context, s sshServerRecord, sessionID string) (_ *sshOpenConnection, result error) {
	ctx, cancel := context.WithTimeout(ctx, sshHandshakeTimeout)
	defer cancel()
	var resolve = net.DefaultResolver.LookupNetIP
	if a.sshResolveIP != nil {
		resolve = a.sshResolveIP
	}
	addresses, err := resolve(ctx, "ip", s.Host)
	if err != nil || len(addresses) == 0 {
		return nil, sshDialTransportError(ctx, err)
	}
	var target netip.Addr
	for _, ip := range addresses {
		if dialpolicy.SSHAllowed(ip, a.cfg.SSHServerDenyCIDRs) {
			target = ip.Unmap()
			break
		}
	}
	if !target.IsValid() {
		return nil, &sshDialFailure{code: "ssh_dial_denied"}
	}
	addr := net.JoinHostPort(target.String(), strconv.Itoa(s.Port))
	dial := (&net.Dialer{}).DialContext
	if a.sshDialContext != nil {
		dial = a.sshDialContext
	}
	conn, err := dial(ctx, "tcp", addr)
	if err != nil {
		return nil, sshDialTransportError(ctx, err)
	}
	deadline, _ := ctx.Deadline()
	if err = conn.SetDeadline(deadline); err != nil {
		_ = conn.Close()
		return nil, sshDialTransportError(ctx, err)
	}
	stopCancellation := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopCancellation()
	opened := &sshOpenConnection{}
	defer func() {
		if result != nil {
			_ = conn.Close()
			opened.release()
		}
	}()
	var callbackErr error
	hostVerified := false
	var credential *secretmem.Buf
	defer func() {
		if credential != nil && s.AuthMethod != "password" {
			credential.Free()
		}
	}()
	load := func() (*secretmem.Buf, error) {
		if credential == nil && callbackErr == nil {
			credential, callbackErr = a.loadSSHCredential(ctx, s, sessionID, opened)
		}
		return credential, callbackErr
	}
	config := &ssh.ClientConfig{
		User: s.Username, HostKeyAlgorithms: sshPinnedHostAlgorithms(s.HostKey.Algorithm),
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			callbackErr = a.sshHostKeyCallback(ctx, s, key)
			hostVerified = callbackErr == nil
			return callbackErr
		},
	}
	if s.AuthMethod == "password" {
		config.Auth = []ssh.AuthMethod{ssh.PasswordCallback(func() (string, error) {
			buf, err := load()
			if err != nil {
				return "", err
			}
			return string(buf.Bytes()), nil
		})}
	} else {
		config.Auth = []ssh.AuthMethod{ssh.PublicKeysCallback(func() ([]ssh.Signer, error) {
			buf, err := load()
			if err != nil {
				return nil, err
			}
			signer, err := parseSSHKey(buf.Bytes())
			if err != nil {
				callbackErr = err
				return nil, err
			}
			return []ssh.Signer{signer}, nil
		})}
	}
	cc, chans, reqs, err := ssh.NewClientConn(conn, addr, config)
	if err != nil {
		var negotiation *ssh.AlgorithmNegotiationError
		switch {
		case callbackErr != nil:
			return nil, callbackErr
		case s.HostKey.State == "trusted" && errors.As(err, &negotiation) && negotiation.What == "host key":
			return nil, a.discoverChangedSSHHostKey(ctx, dial, addr, s)
		case hostVerified && ctx.Err() == nil && !errors.Is(err, context.DeadlineExceeded):
			return nil, &sshDialFailure{code: "ssh_auth_failed"}
		default:
			return nil, sshDialTransportError(ctx, err)
		}
	}
	if !stopCancellation() {
		_ = cc.Close()
		return nil, sshDialTransportError(ctx, ctx.Err())
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = cc.Close()
		return nil, sshDialTransportError(ctx, err)
	}
	if credential == nil {
		// Some servers allow the "none" method. Reject unprotected logins.
		_ = cc.Close()
		return nil, &sshDialFailure{code: "ssh_auth_failed"}
	}
	opened.client = ssh.NewClient(cc, chans, reqs)
	return opened, nil
}

func sshDialTransportError(ctx context.Context, err error) error {
	var netErr net.Error
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout() {
		return &sshDialFailure{code: "ssh_timeout"}
	}
	return &sshDialFailure{code: "ssh_unreachable"}
}

// Discover a replacement key on the same checked IP without an authentication method.
func (a *App) discoverChangedSSHHostKey(ctx context.Context,
	dial func(context.Context, string, string) (net.Conn, error), addr string, s sshServerRecord,
) error {
	failure := &sshDialFailure{code: "ssh_host_key_changed", facts: &wire.SSHHostKeyFacts{
		TrustedAlgorithm: s.HostKey.Algorithm, TrustedFingerprint: s.HostKey.Fingerprint,
	}}
	conn, err := dial(ctx, "tcp", addr)
	if err != nil {
		return failure
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return failure
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	cc, _, _, _ := ssh.NewClientConn(conn, addr, &ssh.ClientConfig{User: s.Username,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			algorithm, fp := key.Type(), ssh.FingerprintSHA256(key)
			if err := a.recordSSHHostIdentity(ctx, s, algorithm, fp, false); err == nil {
				failure.facts.Algorithm, failure.facts.Fingerprint = algorithm, fp
			}
			return failure
		},
	})
	if cc != nil {
		_ = cc.Close()
	}
	return failure
}
