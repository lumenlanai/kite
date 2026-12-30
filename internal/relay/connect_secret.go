package relay

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"

	"github.com/lumenlanai/kite/internal/relay/addon"
)

const (
	connectCheckTimeout = 30 * time.Second
	// Leaves room inside the check for reaching the plugin's computer.
	connectHealthSeconds = 20
	vaultSecretLimit     = 200
	vaultNameRunes       = 60
	accountLabelRunes    = 120
)

// connectInput is one way of filling in a secret: a stored item, new field
// values, or a reference into the edition's custody.
type connectInput struct {
	MethodID  string            `json:"methodId"`
	ItemID    string            `json:"itemId,omitempty"`
	Name      string            `json:"name,omitempty"`
	Fields    map[string]string `json:"fields,omitempty"`
	ExpiresOn string            `json:"expiresOn,omitempty"`
	Ref       string            `json:"credentialRef,omitempty"`

	autoName   bool              // the name came from the manifest, not from the member
	installing bool              // named at installation: the plugin cannot be asked to try it yet
	serverKey  *ext.OpsServerKey // a server's key as just read from it; else the stored one
	replace    *bool             // the older ops entry points say which they expect
	after      func(*sql.Tx) error
}

// connectTarget is the plugin a secret is being connected to.
type connectTarget struct {
	actor    string
	install  addonInstall
	service  mcpService
	manifest *addon.Manifest
	method   addon.ConnectMethod
	unasked  bool // still being prepared: a wrong key shows when it is first used
}

func (a *App) connectTargetFor(ctx context.Context, actor string, service mcpService, methodID string) (connectTarget, error) {
	target := connectTarget{actor: actor, service: service}
	install, err := a.addons.getInstall(ctx, service.AddonInstallID)
	if err != nil {
		return target, err
	}
	if install.State == "revoked" {
		return target, addonProblem{Code: "plugin_revoked", AvailableVersion: install.AvailableVersion.String}
	}
	target.install = install
	if target.manifest, err = install.manifest(); err != nil {
		return target, err
	}
	method, ok := target.manifest.SecretMethod(methodID)
	if !ok {
		return target, mcpFailure("mcp_input_invalid", "methodId")
	}
	target.method = method
	return target, nil
}

// connectPastedToken serves the older single-token entry point.
func (a *App) connectPastedToken(ctx context.Context, service mcpService, actor, token, ref string) error {
	in := connectInput{Ref: ref, autoName: true}
	if token != "" {
		target, err := a.connectTargetFor(ctx, actor, service, "")
		if err != nil {
			return err
		}
		if len(target.method.Fields) != 1 {
			return mcpFailure("mcp_input_invalid", "token")
		}
		in.Fields = map[string]string{target.method.Fields[0].Key: token}
	}
	return a.connectSecret(ctx, actor, service, in)
}

// connectSecret is the one way a plugin gets a secret. It checks the value
// before taking any lock, then stores it and writes the connection together.
func (a *App) connectSecret(ctx context.Context, actor string, service mcpService, in connectInput) error {
	target, err := a.connectTargetFor(ctx, actor, service, in.MethodID)
	if err != nil {
		return err
	}
	if err := validateNotifyConnectFields(target.manifest, in.Fields); err != nil {
		return err
	}
	switch external := a.mcpCredentialVault() != nil; {
	case external && in.Ref == "":
		return mcpFailure("connect_use_vault", "")
	case !external && in.Ref != "":
		return mcpFailure("mcp_input_invalid", "credentialRef")
	case external && a.custodyRefuses(ctx, target.manifest, target.method):
		return mcpFailure("connect_method_unavailable", "methodId")
	}
	current, err := a.mcpReadBinding(ctx, service.ID, actor)
	if err != nil {
		return err
	}
	if current.State == "revoked" {
		return mcpFailure("mcp_access_revoked", "")
	}
	write := vaultBinding{ServiceID: service.ID, Member: actor, MethodID: target.method.ID, ItemID: in.ItemID}
	verified := in.Ref != ""
	if verified {
		if in.Ref, write.ExpiresAt, err = a.verifyCustodyRef(ctx, target, in); err != nil {
			return err
		}
		write.Ref = in.Ref
	}
	recipient, err := json.Marshal(recipientOf(target.install, target.manifest, target.method))
	if err != nil {
		return err
	}
	write.Recipient = string(recipient)
	credential, staged, source, err := a.connectCandidate(ctx, target, in, verified)
	if err != nil {
		return err
	}
	defer credential.Ops.Close()
	if notifyWebhookMethod(target.manifest, target.method) {
		checkFields := notifyCredentialFields(target.method, credential)
		defer clearFields(checkFields)
		if len(checkFields) != len(target.method.Fields) {
			return mcpFailure("mcp_input_invalid", "credentialRef")
		}
		if err := validateNotifySecretFields(target.manifest, checkFields); err != nil {
			return err
		}
	}
	if staged != nil {
		write.ItemID = staged.Ref
	}
	target.unasked = in.installing && target.install.State == "installing"
	if !verified || a.connectCheckable(ctx, target) {
		if write.Account, err = a.checkConnectSecret(ctx, target, credential); err != nil {
			return err
		}
	}
	// A signed-in account this replaces is given up like a disconnected one. It
	// is read only now: checking takes a while and the member may have signed in
	// or the sign-in been renewed meanwhile.
	var replaced *grantHandle
	defer func() { replaced.clear() }()
	err = errConnectionMoved
	for try := 0; try < 3 && errors.Is(err, errConnectionMoved); try++ {
		if current, err = a.mcpReadBinding(ctx, service.ID, actor); err != nil {
			return err
		}
		replaced.clear()
		replaced = a.holdGrant(ctx, service, current)
		err = a.writeConnection(ctx, target, current, write, staged, in)
	}
	if errors.Is(err, errConnectionMoved) {
		return mcpFailure("conflict", "")
	}
	if err != nil {
		return err
	}
	a.mcp.upstream.dropSession(service.ID, actor)
	if replaced != nil {
		a.releaseGrant(context.WithoutCancel(ctx), replaced)
		a.dropCustody(context.WithoutCancel(ctx), service.ID, actor, replaced.ref)
	}
	if staged != nil {
		a.auditConnect(AuditMCPVaultItemSet, actor, write.ItemID, map[string]any{"op": "create", "connections": 1})
	}
	a.auditConnect("mcp.binding.token", actor, service.ID, map[string]any{"source": source, "itemId": write.ItemID, "methodId": write.MethodID})
	a.mcpBindingChanged(ctx, service, actor)
	return nil
}

// custodyBindingRe is the binding id the custody application hands out.
var custodyBindingRe = regexp.MustCompile(`^mb_[A-Za-z0-9_-]{2,64}$`)

const custodyRefPrefix = "keytail:"

// verifyCustodyRef is the one place a custody reference is checked and put in
// its stored form. It returns the date the custody application says it ends.
func (a *App) verifyCustodyRef(ctx context.Context, target connectTarget, in connectInput) (string, sql.NullInt64, error) {
	var none sql.NullInt64
	bindingID := strings.TrimPrefix(in.Ref, custodyRefPrefix)
	if !custodyBindingRe.MatchString(bindingID) {
		return "", none, mcpFailure("mcp_input_invalid", "credentialRef")
	}
	vault, ok := a.mcpCredentialVault().(ext.OpsVaultBinding)
	if !ok {
		return "", none, mcpFailure("mcp_vault_unreachable", "")
	}
	key := in.serverKey
	if key == nil {
		key = target.service.Auth.ServerKey
	}
	expires, err := vault.VerifyOpsBinding(ctx, target.actor, target.service.ID, bindingID,
		a.secretCredentialSpec(ctx, target.service, target.method.ID), key)
	if errors.Is(err, ext.ErrMCPCredentialGone) {
		err = mcpFailure("mcp_credential_not_found", "credentialRef")
	}
	if err != nil {
		return "", none, err
	}
	return custodyRefPrefix + bindingID, opsTimestamp(expires), nil
}

// connectCandidate reads or prepares the value to be checked. staged is set
// only when the value is new and still has to be stored.
func (a *App) connectCandidate(ctx context.Context, target connectTarget, in connectInput, verified bool) (mcpCredential, *stagedSecret, string, error) {
	var none mcpCredential
	switch {
	case in.Ref != "":
		// A reference the custody application just verified is only read again
		// when there is something to check it against.
		if verified && !a.connectCheckable(ctx, target) && !notifyWebhookMethod(target.manifest, target.method) {
			return none, nil, "vault", nil
		}
		use := a.secretCredentialContext(ctx, target.service, target.method.ID, newOpsID(time.Now()))
		credential, err := a.useMCPCredential(use, target.actor, in.Ref, target.service.ID)
		if errors.Is(err, ext.ErrMCPCredentialGone) {
			err = mcpFailure("mcp_credential_not_found", "credentialRef")
		}
		credential.method = target.method.ID
		return credential, nil, "vault", err
	case in.ItemID != "":
		credential, err := a.selectedSecret(ctx, target, in.ItemID)
		return credential, nil, "selected", err
	default:
		staged, fields, err := a.stageSecret(ctx, target.actor, vaultType(target.manifest, target.method), in)
		if err != nil {
			return none, nil, "", err
		}
		defer clearFields(fields)
		credential, err := fieldCredential(fields, target.method.ID)
		return credential, &staged, "new", err
	}
}

func fieldCredential(fields map[string][]byte, method string) (mcpCredential, error) {
	credential, err := ext.NewOpsCredential(fields)
	if err != nil {
		return mcpCredential{}, mcpFailure("mcp_input_invalid", "fields")
	}
	return mcpCredential{Ops: credential, method: method}, nil
}

// selectedSecret opens one of the member's own secrets that fits the method.
// Someone else's item and a missing one get the same answer.
func (a *App) selectedSecret(ctx context.Context, target connectTarget, id string) (mcpCredential, error) {
	var none mcpCredential
	row, err := a.mcp.store.getVaultItem(ctx, "member", target.actor, id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !secretFits(row, vaultType(target.manifest, target.method).Key, fieldKeys(target.method.Fields)) {
		return none, mcpFailure("vault_item_not_found", "")
	}
	if err != nil {
		return none, err
	}
	held, err := a.mcp.vault.Open(ctx, vaultKey{Scope: "member", ScopeID: target.actor}, id)
	if err != nil {
		return none, err
	}
	defer held.clear()
	if err := validateNotifySecretFields(target.manifest, held.Fields); err != nil {
		return none, err
	}
	return fieldCredential(held.Fields, target.method.ID)
}

func secretFits(row vaultRow, typeKey string, keys []string) bool {
	var labels vaultLabels
	return row.Kind == "secret" && row.TypeKey == typeKey && json.Unmarshal(row.Labels, &labels) == nil && slices.Equal(labels.keys(), keys)
}

// stageSecret validates new field values and encrypts them. The returned
// fields are the caller's to clear.
func (a *App) stageSecret(ctx context.Context, actor string, kind wire.VaultType, in connectInput) (stagedSecret, map[string][]byte, error) {
	var none stagedSecret
	labels := vaultLabels{Site: kind.Site, Type: kind.Type, Fields: kind.Fields}
	fields, expires, err := secretValues(labels, in.Fields, in.ExpiresOn)
	if err != nil {
		return none, nil, err
	}
	name := strings.TrimSpace(in.Name)
	if in.autoName {
		name = mcpTrimRunes(cmp.Or(kind.Site.ZH, kind.Site.EN), vaultNameRunes)
	} else if name == "" || len([]rune(name)) > vaultNameRunes || strings.ContainsFunc(name, unicode.IsControl) ||
		containsValue(name, fields) {
		clearFields(fields)
		return none, nil, mcpFailure("mcp_input_invalid", "name")
	}
	count, err := a.mcp.store.secretCount(ctx, actor)
	if err == nil && count >= vaultSecretLimit {
		err = mcpError{code: "mcp_input_invalid", field: "name", limit: vaultSecretLimit}
	}
	if err != nil {
		clearFields(fields)
		return none, nil, err
	}
	staged, err := a.mcp.vault.Stage(ctx, vaultKey{Scope: "member", ScopeID: actor}, vaultMaterial{
		Fields: fields, ExpiresAt: expires, Item: &vaultItemMeta{Name: name, TypeKey: kind.Key, Labels: labels},
	}, 0)
	if err != nil {
		clearFields(fields)
		return none, nil, err
	}
	return staged, fields, nil
}

// secretValues checks that exactly the declared fields are filled in and reads
// the optional expiry date, which lasts to the end of that day.
func secretValues(labels vaultLabels, values map[string]string, expiresOn string) (map[string][]byte, int64, error) {
	if !slices.Equal(labels.keys(), slices.Sorted(maps.Keys(values))) {
		return nil, 0, mcpFailure("mcp_input_invalid", "fields")
	}
	var expires int64
	if expiresOn != "" {
		day, err := time.Parse(time.DateOnly, expiresOn)
		expires = day.Add(24*time.Hour).UnixMilli() - 1
		if err != nil || expires <= mcpNow() {
			return nil, 0, mcpFailure("mcp_input_invalid", "expiresOn")
		}
	}
	fields := make(map[string][]byte, len(values))
	for key, value := range values {
		if !validMCPToken(value) {
			clearFields(fields)
			return nil, 0, mcpFailure("mcp_input_invalid", "fields")
		}
		fields[key] = []byte(value)
	}
	return fields, expires, nil
}

func containsValue(text string, fields map[string][]byte) bool {
	for _, value := range fields {
		if len(value) > 0 && strings.Contains(text, string(value)) {
			return true
		}
	}
	return false
}

// writeConnection commits the item, the connection and the checks on both, and
// ends an authorization under way, which would otherwise replace it. read is the
// connection the caller holds the token of.
func (a *App) writeConnection(ctx context.Context, target connectTarget, read mcpBinding, write vaultBinding, staged *stagedSecret, in connectInput) error {
	release, err := a.mcp.bindingLocks.LockCtx(ctx, target.service.ID+"|"+target.actor)
	if err != nil {
		return err
	}
	defer release()
	return a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		if err := lockAddonService(ctx, tx, target.service.ID, target.install.ID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return mcpFailure("mcp_service_not_found", "")
			}
			return err
		}
		current, err := a.mcp.store.bindingForUpdate(ctx, tx, target.service.ID, target.actor)
		found := !errors.Is(err, sql.ErrNoRows)
		if found && err != nil {
			return err
		}
		if current.Stored == "revoked" {
			return mcpFailure("mcp_access_revoked", "")
		}
		if current.Stored != read.Stored || current.UpdatedAt != read.UpdatedAt {
			return errConnectionMoved
		}
		if in.replace != nil {
			// Choosing the reference already in place changes nothing.
			if write.Ref != "" && current.Stored == "authorized" && current.CredentialRef == write.Ref {
				// The key may have been renewed in custody since. updated_at
				// is the connection's version, so it stays.
				// The row is locked, so no write means it already said this.
				err := a.mcp.store.setCustodyExpiry(ctx, tx, current, write.ExpiresAt)
				if errors.Is(err, errBindingStateChanged) {
					return nil
				}
				return err
			}
			replaceable := current.Stored == "authorized" || current.Stored == "expired"
			// A row whose item was deleted has no state: nothing is connected.
			connected := found && current.Stored != "pending" && current.State != ""
			if *in.replace && !replaceable || !*in.replace && connected {
				return mcpFailure("mcp_binding_required", "")
			}
		}
		if err := connectBinding(ctx, tx, write); err != nil {
			return err
		}
		if _, err := cancelFlows(ctx, tx, target.service.ID, target.actor, "", flowEndedByConnect); err != nil {
			return err
		}
		if staged != nil {
			if err := staged.Commit(tx); err != nil {
				return err
			}
		}
		if err := deleteGrantItem(ctx, tx, target.service.ID, target.actor); err != nil {
			return err
		}
		if write.ItemID != "" {
			if err := shareVaultItem(ctx, tx, target.actor, write.ItemID); err != nil {
				return err
			}
		}
		if in.after != nil {
			return in.after(tx)
		}
		return nil
	})
}

func (a *App) auditConnect(kind ext.AuditKind, actor, target string, details map[string]any) {
	if a.audit == nil {
		return
	}
	detail, _ := json.Marshal(details)
	a.audit.Log(AuditEntry{At: time.Now().UTC(), Kind: kind, Actor: actor, Target: target, Result: "ok", Detail: string(detail)})
}

// healthTool is the plugin's own way to try a secret: a read tool declared for
// health that needs no arguments.
func (a *App) healthTool(ctx context.Context, service mcpService, manifest *addon.Manifest) string {
	var catalog []mcpCatalogTool
	for _, name := range slices.Sorted(maps.Keys(manifest.Tools)) {
		if tool := manifest.Tools[name]; tool.Role != "health" || tool.Risk != "read" {
			continue
		}
		if catalog == nil {
			catalog, _ = a.mcp.store.listTools(ctx, service.ID)
		}
		required := false
		for _, row := range catalog {
			var schema struct {
				Required []string `json:"required"`
			}
			if row.Name == name && json.Unmarshal(row.InputSchema, &schema) == nil {
				required = len(schema.Required) != 0
			}
		}
		if !required {
			return name
		}
	}
	return ""
}

func addonHasRemote(manifest *addon.Manifest) bool {
	for _, server := range manifest.Servers {
		if server.URL != "" {
			return true
		}
	}
	return false
}

// connectCheckable says whether a value is tried before it is saved. Plugins
// older than protocol 1.2 cannot tell a bad key from other failures.
func (a *App) connectCheckable(ctx context.Context, target connectTarget) bool {
	if target.method.Account != nil && target.method.Delivery.Header != nil || addonHasRemote(target.manifest) {
		return true
	}
	return target.manifest.Connect != nil && target.method.Delivery.Mode == "handoff" &&
		a.healthTool(ctx, target.service, target.manifest) != ""
}

// checkConnectSecret tries the value and returns the account name when the
// service gives one. It runs before any lock or write.
func (a *App) checkConnectSecret(ctx context.Context, target connectTarget, credential mcpCredential) (string, error) {
	if !a.connectCheckable(ctx, target) {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(withMCPEgressActor(ctx, target.actor, "check"), connectCheckTimeout)
	defer cancel()
	switch {
	case target.method.Account != nil && target.method.Delivery.Header != nil:
		return a.probeConnectAccount(ctx, target, credential)
	case addonHasRemote(target.manifest):
		err := a.probeAddonBinding(ctx, target.service, target.actor, credential)
		var problem addonProblem
		switch {
		case err == nil:
			return "", nil
		case mcpUpstreamStatus(err, http.StatusUnauthorized) || mcpUpstreamStatus(err, http.StatusForbidden):
			return "", mcpFailure("connect_credential_rejected", "")
		case errors.As(err, &problem) && problem.Code == "plugin_revoked":
			return "", err
		}
		return "", mcpFailure("mcp_endpoint_unreachable", "")
	case target.unasked:
		return "", nil
	default:
		return "", a.probeConnectHealth(ctx, target, credential)
	}
}

// probeConnectHealth runs the health tool with the candidate: nothing is read
// from the database, recorded as an operation or asked of the member.
func (a *App) probeConnectHealth(ctx context.Context, target connectTarget, credential mcpCredential) error {
	name := a.healthTool(ctx, target.service, target.manifest)
	call := opsCall{ID: newOpsID(time.Now()), Member: target.actor, Risk: "read", Via: "internal"}
	ctx = context.WithValue(ctx, addonTimeLimitKey{}, connectHealthSeconds)
	_, err := a.executeAddonTool(a.secretCredentialContext(ctx, target.service, target.method.ID, call.ID), call, target.service,
		mcpCatalogTool{Name: name, Risk: "read", ReadOnly: true}, nil, false, credential, mcpBinding{}, nil)
	var problem addonProblem
	switch {
	case err == nil:
		return nil
	case errors.As(err, &problem) && problem.Code == "ops_permission_denied":
		return nil // the key works; it just may not do this
	case errors.As(err, &problem) && problem.Code == "credential_rejected":
		return mcpFailure("connect_credential_rejected", "")
	case errors.As(err, &problem) && problem.Code == "plugin_unavailable" && target.install.State != "active":
		return err // the plugin is not ready; the vendor was never asked
	}
	return mcpFailure("mcp_endpoint_unreachable", "")
}

func (a *App) probeConnectAccount(ctx context.Context, target connectTarget, credential mcpCredential) (string, error) {
	unreachable := mcpFailure("mcp_endpoint_unreachable", "")
	address, err := url.Parse(target.method.Account.URL)
	header := target.method.Delivery.Header
	if err != nil || !addonHTTPS(address) || !addonAllowsHost(target.method.Delivery.Hosts, address.Hostname()) {
		return "", unreachable
	}
	secrets, plain := addonCredentialValues(target.manifest, credential)
	value := secrets[header.Field]
	if len(value) == 0 {
		value = plain[header.Field]
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address.String(), nil)
	if err != nil {
		return "", unreachable
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set(header.Name, header.Prefix+string(value))
	probe := target.service
	probe.Endpoint = address.String()
	response, err := a.mcp.upstream.outbound.do(probe.outboundFor(target.actor, "check"), request)
	if err != nil {
		return "", unreachable
	}
	defer func() { _ = response.Body.Close() }()
	switch {
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		return "", mcpFailure("connect_credential_rejected", "")
	case response.StatusCode < 200 || response.StatusCode >= 300:
		return "", unreachable
	}
	var body any
	if json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&body) != nil {
		return "", nil
	}
	return accountLabel(body, target.method.Account.Field, secrets), nil
}

// accountLabel is outside content: cut, stripped of control characters, and
// dropped entirely when it repeats a value that was filled in.
func accountLabel(body any, path string, secrets map[string][]byte) string {
	for _, part := range strings.Split(path, ".") {
		object, ok := body.(map[string]any)
		if !ok {
			return ""
		}
		body = object[part]
	}
	text, _ := body.(string)
	text = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, text))
	if containsValue(text, secrets) {
		return ""
	}
	return mcpTrimRunes(text, accountLabelRunes)
}

func (a *App) postConnectionSecret(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	var in connectInput
	if decodeStrictJSONBody(c, 80<<10, &in) != nil {
		writeMCPError(c, mcpFailure("mcp_input_invalid", ""))
		return
	}
	ctx := c.Request.Context()
	_, service, _, err := a.getAddon(ctx, actor, c.Param("id"), false)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	chosen := 0
	for _, filled := range []bool{in.ItemID != "", in.Name != "" || len(in.Fields) != 0 || in.ExpiresOn != "", in.Ref != ""} {
		if filled {
			chosen++
		}
	}
	if chosen != 1 {
		writeMCPError(c, mcpFailure("mcp_input_invalid", ""))
		return
	}
	if err := a.connectSecret(ctx, actor, service, in); err != nil {
		writeMCPError(c, err)
		return
	}
	install, service, manifest, err := a.getAddon(ctx, actor, c.Param("id"), false)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	c.JSON(http.StatusOK, a.addonView(ctx, actor, install, service, manifest))
}
