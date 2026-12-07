package relay

import (
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strconv"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/ssh"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/wire"
)

type sshServerHTTP struct{ app *App }

func (a *App) mountSSHServerRoutes(web *gin.RouterGroup) {
	if !a.sshServersOn {
		return
	}
	h := sshServerHTTP{a}
	group := web.Group("/ssh-servers", func(c *gin.Context) {
		raw, _ := c.Get(ext.CtxIdentity)
		identity, _ := raw.(Identity)
		if isDevEscapeActor(webActor(c)) || identity.IsDelegated() {
			c.AbortWithStatus(http.StatusForbidden)
		}
	})
	group.GET("", h.list)
	group.POST("", a.denyDemo("ssh.server.create"), h.create)
	group.PATCH("/:id", a.denyDemo("ssh.server.update"), h.update)
	group.PUT("/:id/credential", personalVaultNoStore, a.denyDemo("ssh.credential.set"), h.setCredential)
	group.POST("/:id/host-key", a.denyDemo("ssh.hostkey.trust"), h.trustHostKey)
	group.POST("/:id/state", a.denyDemo("ssh.server.state"), h.setState)
	group.DELETE("/:id", a.denyDemo("ssh.server.delete"), h.remove)
	group.GET("/:id/usage", h.usage)
}

const sshMaxRequestBytes = 128 * 1024

func decodeSSHRequest(c *gin.Context, dst any) bool {
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, sshMaxRequestBytes+1))
	defer clear(raw)
	if err != nil || len(raw) > sshMaxRequestBytes || jsonx.DecodeStrict(raw, dst) != nil {
		sshReplyError(c, errSSHInvalid)
		return false
	}
	return true
}

func sshReplyError(c *gin.Context, err error) {
	var code sshAPIError
	if !errors.As(err, &code) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"code": "request_unavailable"})
		return
	}
	status := http.StatusBadRequest
	switch code {
	case errSSHServerNotFound:
		status = http.StatusNotFound
	case errSSHManage:
		status = http.StatusForbidden
	case errSSHVersion, errSSHHostUnverified:
		status = http.StatusConflict
	case errSSHUnavailable:
		status = http.StatusServiceUnavailable
	}
	c.JSON(status, gin.H{"code": code})
}

func (h sshServerHTTP) list(c *gin.Context) {
	limit := 50
	if raw := c.Query("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 {
			sshReplyError(c, errSSHInvalid)
			return
		}
		limit = min(100, parsed)
	}
	cursor := c.Query("cursor")
	if len(cursor) > 64 {
		sshReplyError(c, errSSHInvalid)
		return
	}
	page, err := h.app.sshList(c.Request.Context(), webActor(c), cursor, limit)
	if err != nil {
		sshReplyError(c, err)
		return
	}
	c.JSON(http.StatusOK, page)
}

func (h sshServerHTTP) create(c *gin.Context) {
	var req wire.SSHServerCreateRequest
	if !decodeSSHRequest(c, &req) {
		return
	}
	s, err := h.app.createSSHServer(c.Request.Context(), webActor(c), req)
	if err != nil {
		sshReplyError(c, err)
		return
	}
	c.JSON(http.StatusOK, s)
}

func (h sshServerHTTP) update(c *gin.Context) {
	var raw json.RawMessage
	if !decodeSSHRequest(c, &raw) {
		return
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		sshReplyError(c, errSSHInvalid)
		return
	}
	if _, present := fields["scope"]; present {
		sshReplyError(c, errSSHScopeImmutable)
		return
	}
	var req wire.SSHServerUpdateRequest
	if jsonx.DecodeStrict(raw, &req) != nil {
		sshReplyError(c, errSSHInvalid)
		return
	}
	s, retargeted, err := h.app.updateSSHServer(c.Request.Context(), webActor(c), c.Param("id"), req)
	if err != nil {
		sshReplyError(c, err)
		return
	}
	h.audit(c, ext.AuditSSHServerUpdate, s.ServerID)
	if retargeted {
		h.app.closeHostedServer(s.ServerID, "server_disabled")
	}
	c.JSON(http.StatusOK, s.SSHServerView)
}

func prepareSSHCredential(req wire.SSHServerCredentialRequest) ([]byte, error) {
	switch req.AuthMethod {
	case "password":
		if req.PrivateKey != "" || req.Passphrase != "" {
			return nil, errSSHInvalid
		}
		if len(req.Password) < 8 {
			return nil, errSSHPasswordShort
		}
		return []byte(req.Password), nil
	case "key":
		if req.Password != "" || req.PrivateKey == "" {
			return nil, errSSHInvalid
		}
		if len(req.PrivateKey) < 8 {
			return nil, errSSHKeyInvalid
		}
		body := make([]byte, 4+len(req.PrivateKey)+len(req.Passphrase))
		binary.BigEndian.PutUint32(body, uint32(len(req.PrivateKey)))
		copy(body[4:], req.PrivateKey)
		copy(body[4+len(req.PrivateKey):], req.Passphrase)
		if _, err := parseSSHKey(body); err != nil {
			clear(body)
			return nil, err
		}
		return body, nil
	default:
		return nil, errSSHInvalid
	}
}

func parseSSHKey(body []byte) (ssh.Signer, error) {
	privateKey, passphrase := splitSSHKey(body)
	if len(privateKey) == 0 {
		return nil, errSSHKeyInvalid
	}
	var signer ssh.Signer
	var err error
	if len(passphrase) > 0 {
		signer, err = ssh.ParsePrivateKeyWithPassphrase(privateKey, passphrase)
	} else {
		signer, err = ssh.ParsePrivateKey(privateKey)
	}
	if err != nil {
		var missing *ssh.PassphraseMissingError
		if errors.Is(err, x509.IncorrectPasswordError) || errors.As(err, &missing) {
			return nil, errSSHPassphraseWrong
		}
		return nil, errSSHKeyInvalid
	}
	return signer, nil
}

func splitSSHKey(body []byte) (privateKey, passphrase []byte) {
	if len(body) < 4 {
		return nil, nil
	}
	keySize := int(binary.BigEndian.Uint32(body))
	if keySize < 1 || keySize > len(body)-4 {
		return nil, nil
	}
	return body[4 : 4+keySize], body[4+keySize:]
}

func sshCredentialAAD(id, server string, rev uint64) string {
	return "sshcred|" + id + "|" + server + "|" + strconv.FormatUint(rev, 10)
}

func (h sshServerHTTP) setCredential(c *gin.Context) {
	var req wire.SSHServerCredentialRequest
	if !decodeSSHRequest(c, &req) {
		return
	}
	ctx, actor := c.Request.Context(), webActor(c)
	s, err := h.app.saveSSHCredential(ctx, actor, c.Param("id"), req)
	if err != nil {
		sshReplyError(c, err)
		return
	}
	h.audit(c, ext.AuditSSHCredentialSet, s.ServerID)
	c.JSON(http.StatusOK, wire.SSHServerCredentialResponse{Credential: *s.Credential})
}

func (h sshServerHTTP) trustHostKey(c *gin.Context) {
	var req wire.SSHServerHostKeyRequest
	if !decodeSSHRequest(c, &req) {
		return
	}
	s, err := h.app.trustSSHHost(c.Request.Context(), webActor(c), c.Param("id"), req)
	if err != nil {
		sshReplyError(c, err)
		return
	}
	h.audit(c, ext.AuditSSHHostKeyTrust, s.ServerID)
	c.JSON(http.StatusOK, s.SSHServerView)
}

func (h sshServerHTTP) setState(c *gin.Context) {
	var req wire.SSHServerStateRequest
	if !decodeSSHRequest(c, &req) {
		return
	}
	if req.State != "active" && req.State != "disabled" {
		sshReplyError(c, errSSHInvalid)
		return
	}
	s, err := h.app.setSSHServerState(c.Request.Context(), webActor(c), c.Param("id"), req.ExpectedVersion, req.State)
	if err != nil {
		sshReplyError(c, err)
		return
	}
	h.audit(c, ext.AuditSSHServerState, s.ServerID)
	if req.State == "disabled" {
		h.app.closeHostedServer(s.ServerID, "server_disabled")
	}
	c.JSON(http.StatusOK, s.SSHServerView)
}

func (h sshServerHTTP) remove(c *gin.Context) {
	v, err := strconv.ParseUint(c.Query("expectedVersion"), 10, 64)
	if err != nil || v == 0 {
		sshReplyError(c, errSSHInvalid)
		return
	}
	s, err := h.app.setSSHServerState(c.Request.Context(), webActor(c), c.Param("id"), v, "deleted")
	if err != nil {
		sshReplyError(c, err)
		return
	}
	h.audit(c, ext.AuditSSHServerDelete, s.ServerID)
	h.app.closeHostedServer(s.ServerID, "server_disabled")
	c.Status(http.StatusNoContent)
}

func (h sshServerHTTP) usage(c *gin.Context) {
	if h.app.sshDB == nil {
		sshReplyError(c, errSSHUnavailable)
		return
	}
	ctx, actor := c.Request.Context(), webActor(c)
	s, err := findSSHServer(ctx, h.app.sshDB, c.Param("id"), false)
	if err != nil {
		sshReplyError(c, err)
		return
	}
	access, err := h.app.sshAccessFor(ctx, actor, s)
	if err != nil {
		sshReplyError(c, err)
		return
	}
	cursor := c.Query("cursor")
	ownUsage := false
	records := []wire.SSHServerUsageRecord{}
	for _, session := range h.app.sessions.List() {
		if session.ServerID != s.ServerID || !access.Manage && session.StartedBy != actor {
			continue
		}
		ownUsage = ownUsage || session.StartedBy == actor
		if session.ID <= cursor {
			continue
		}
		record := wire.SSHServerUsageRecord{SessionID: session.ID, StartedBy: session.StartedBy,
			Operator: session.Operator, Via: "terminal", StartedAt: session.StartedAt.UnixMilli(), EndCode: session.Code}
		if session.Operator != "" {
			record.Via = "delegate"
		}
		if session.EndedAt != nil {
			endedAt := session.EndedAt.UnixMilli()
			record.EndedAt = &endedAt
		}
		records = append(records, record)
	}
	if !access.Manage && !access.Terminal && !access.Delegate && !ownUsage {
		sshReplyError(c, errSSHServerNotFound)
		return
	}
	sort.Slice(records, func(i, j int) bool { return records[i].SessionID < records[j].SessionID })
	page := wire.SSHServerUsagePage{Records: records}
	const limit = 50
	if len(records) > limit {
		page.Records = records[:limit]
		page.Next = records[limit-1].SessionID
	}
	c.JSON(http.StatusOK, page)
}

func (h sshServerHTTP) audit(c *gin.Context, op AuditKind, id string) {
	ip, ua := auditFrom(c)
	h.app.audit.Log(AuditEntry{Kind: op, Actor: webActor(c), SourceIP: ip, UA: ua, Target: id, Result: "ok"})
}
