package relay

import (
	"encoding/json"
	"net/url"
	"slices"
	"strings"

	"github.com/lumenlanai/kite/wire"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/agenttext"
)

// secretMethod picks a connection's method. A row without one refers to the
// only secret method; with several it has to be connected again.
func secretMethod(manifest *addon.Manifest, id string) (addon.ConnectMethod, bool) {
	methods := manifest.SecretMethods()
	if id == "" {
		if len(methods) != 1 {
			return addon.ConnectMethod{}, false
		}
		return methods[0], true
	}
	i := slices.IndexFunc(methods, func(m addon.ConnectMethod) bool { return m.ID == id })
	if i < 0 {
		return addon.ConnectMethod{}, false
	}
	return methods[i], true
}

// needsBoundRemote reports whether a plugin cannot be prepared, wherever it
// runs, until its account is connected.
func needsBoundRemote(manifest *addon.Manifest) bool {
	if !manifest.TakesConnection() {
		return false
	}
	for _, server := range manifest.Servers {
		if server.URL != "" {
			return true
		}
	}
	return false
}

// bindingMethod is the method a connection was made with, of either kind.
func bindingMethod(manifest *addon.Manifest, id string) (addon.ConnectMethod, bool) {
	if method, ok := oauthMethod(manifest, id); ok {
		return method, true
	}
	return secretMethod(manifest, id)
}

// recipientSignIn is who a signed-in account's tokens are exchanged with.
type recipientSignIn struct {
	Issuer           string `json:"issuer"`
	TokenEndpoint    string `json:"tokenEndpoint"`
	Resource         string `json:"resource,omitempty"`
	RevocationURL    string `json:"revocationUrl,omitempty"`
	RevocationType   string `json:"revocationType,omitempty"`
	RevocationMethod string `json:"revocationMethod,omitempty"`
	RevocationBody   string `json:"revocationBody,omitempty"`
	// The server says it always names itself in its answer.
	IssRequired bool `json:"issRequired,omitempty"`
}

func (r recipientSignIn) revocation() *addon.ConnectRevocation {
	if r.RevocationURL == "" {
		return nil
	}
	return &addon.ConnectRevocation{Type: r.RevocationType, URL: r.RevocationURL, Method: r.RevocationMethod, Body: r.RevocationBody}
}

// signedInAt records the server and endpoints a member was sent to.
func (r connectRecipient) signedInAt(issuer string, client oauthClient) connectRecipient {
	signIn := &recipientSignIn{Issuer: issuer, TokenEndpoint: client.TokenURL, Resource: client.Resource}
	if v := client.Revocation; v != nil {
		signIn.RevocationURL, signIn.RevocationType, signIn.RevocationMethod, signIn.RevocationBody = v.URL, v.Type, v.Method, v.Body
	}
	r.OAuth = signIn
	return r
}

func agreedRecipient(recorded string) connectRecipient {
	var agreed connectRecipient
	if json.Unmarshal([]byte(recorded), &agreed) != nil {
		return connectRecipient{}
	}
	return agreed
}

// connectRecipient is who a member saw would receive the credential.
type connectRecipient struct {
	Kind           string   `json:"kind"`
	Mode           string   `json:"mode"`
	Hosts          []string `json:"hosts"`
	Header         string   `json:"header,omitempty"`
	CredentialType string   `json:"credentialType,omitempty"`
	Fields         []string `json:"fields"`
	// Only for a signed-in account. A manifest that declares no endpoints
	// leaves it empty when compared.
	OAuth *recipientSignIn `json:"oauth,omitempty"`
}

func recipientOf(install addonInstall, manifest *addon.Manifest, method addon.ConnectMethod) connectRecipient {
	out := connectRecipient{Mode: method.Delivery.Mode, CredentialType: method.CredentialType, Fields: fieldKeys(method.Fields)}
	if header := method.Delivery.Header; header != nil {
		out.Header = header.Name + "\n" + header.Prefix + "\n" + header.Field
	}
	out.Hosts = []string{} // the view promises a list even when none is declared
	switch out.Mode {
	case "proxy":
		out.Hosts, out.Kind = append(out.Hosts, method.Delivery.Hosts...), "kite_signs"
		if install.Source != "official" && install.Source != "builtin" {
			out.Kind = "kite_signs_third_party"
		}
	case "service":
		out.Kind = "service"
		for _, server := range manifest.Servers {
			if server.URL != "" {
				out.Hosts = append(out.Hosts, addonURLHost(server.URL))
			}
		}
	default:
		out.Kind, out.Hosts = "plugin_per_call", append(out.Hosts, manifest.Hosts...)
	}
	if o := method.OAuth; o != nil && !o.Discover {
		out.OAuth = &recipientSignIn{Issuer: o.Issuer, TokenEndpoint: o.TokenEndpoint}
		if o.Revocation != nil {
			out.OAuth.RevocationURL = o.Revocation.URL
		}
	}
	slices.Sort(out.Hosts)
	out.Hosts = slices.Compact(out.Hosts)
	return out
}

// covers reports whether what was agreed to still includes next. Fewer hosts,
// or per-call handoff tightened to sending on the plugin's behalf, is covered.
func (r connectRecipient) covers(next connectRecipient) bool {
	for _, host := range next.Hosts {
		if !slices.Contains(r.Hosts, host) {
			return false
		}
	}
	if r.CredentialType != next.CredentialType || !slices.Equal(r.Fields, next.Fields) {
		return false
	}
	if n := next.OAuth; n != nil && (r.OAuth == nil || r.OAuth.Issuer != n.Issuer ||
		r.OAuth.TokenEndpoint != n.TokenEndpoint || n.RevocationURL != "" && r.OAuth.RevocationURL != n.RevocationURL) {
		return false
	}
	if r.Mode == "handoff" && next.Mode == "proxy" {
		return true
	}
	return r.Mode == next.Mode && r.Header == next.Header
}

// consented reports whether the recorded recipient still covers the method. An
// unrecorded one belongs to a connection made before recipients were kept.
func consented(recorded string, next connectRecipient) bool {
	if recorded == "" {
		return true
	}
	var agreed connectRecipient
	return json.Unmarshal([]byte(recorded), &agreed) == nil && agreed.covers(next)
}

// connectionOutgrown reports whether a connection made with the old version, by
// any of its methods, would have to be made again for the next.
func connectionOutgrown(install addonInstall, old, next *addon.Manifest) bool {
	return slices.ContainsFunc(old.ConnectMethods(), func(method addon.ConnectMethod) bool {
		agreed, err := json.Marshal(recipientOf(install, old, method))
		kept, ok := bindingMethod(next, method.ID)
		return err != nil || !ok || !consented(string(agreed), recipientOf(install, next, kept))
	})
}

func fieldKeys(fields []addon.CredentialField) []string {
	keys := make([]string, len(fields))
	for i, field := range fields {
		keys[i] = field.Key
	}
	slices.Sort(keys)
	return keys
}

func wireFields(fields []addon.CredentialField) []wire.OpsCredField {
	out := make([]wire.OpsCredField, len(fields))
	for i, field := range fields {
		out[i] = wire.OpsCredField{Key: field.Key, Label: wire.LocalText(field.Label), Secret: field.Secret}
	}
	return out
}

func catalogText(key string) wire.LocalText {
	return wire.LocalText{ZH: agenttext.T(agenttext.ZH, key, nil), EN: agenttext.T(agenttext.EN, key, nil)}
}

// methodLabel is the manifest's wording, or the generic one for a 1.0/1.1
// declaration, which has none.
func methodLabel(method addon.ConnectMethod) wire.LocalText {
	if label := wire.LocalText(method.Label); label != (wire.LocalText{}) {
		return label
	}
	return catalogText("connect.type." + method.CredentialType)
}

// vaultLabels keeps an item readable after every plugin using it is gone.
type vaultLabels struct {
	Site   wire.LocalText      `json:"site"`
	Type   wire.LocalText      `json:"type"`
	Fields []wire.OpsCredField `json:"fields"`
}

func (l vaultLabels) keys() []string {
	keys := make([]string, len(l.Fields))
	for i, field := range l.Fields {
		keys[i] = field.Key
	}
	slices.Sort(keys)
	return keys
}

// vaultType is what a stored secret has to match to serve a method.
func vaultType(manifest *addon.Manifest, method addon.ConnectMethod) wire.VaultType {
	site, _ := manifest.ConnectSite()
	return wire.VaultType{Key: site.ID + "/" + method.CredentialType, Site: wire.LocalText(site.Name),
		Type: methodLabel(method), Fields: wireFields(method.Fields)}
}

func addonURLHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}
