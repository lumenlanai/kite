// Package deployprofile defines the deployment settings shared by Kite editions.
package deployprofile

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

type Profile struct {
	Schema         int             `json:"schema"`
	Name           string          `json:"name"`
	Region         string          `json:"region"`
	ArtifactForbid []string        `json:"artifactForbid"`
	Daemon         Daemon          `json:"daemon"`
	Relay          Relay           `json:"relay"`
	Web            json.RawMessage `json:"web"`
}

type Daemon struct {
	ReleaseBase            string   `json:"releaseBase"`
	ReleasePublicKey       string   `json:"releasePublicKey"`
	RuntimeMirrorBase      string   `json:"runtimeMirrorBase"`
	KeytailAPIBase         string   `json:"keytailApiBase"`
	TrustedMCPHostSuffixes []string `json:"trustedMcpHostSuffixes"`
}

type Relay struct {
	SiteURL                string   `json:"siteUrl"`
	WebAppBaseURL          string   `json:"webAppBaseUrl"`
	AccountBaseURL         string   `json:"accountBaseUrl"`
	TeamBundleDownloadBase string   `json:"teamBundleDownloadBase"`
	TeamBundleOrigin       string   `json:"teamBundleOrigin"`
	TunnelDomain           string   `json:"tunnelDomain"`
	SSHEgressCIDRs         []string `json:"sshEgressCidrs"`
	DefaultLocale          string   `json:"defaultLocale"`
	PushEnabled            bool     `json:"pushEnabled"`
}

func Parse(data []byte) (Profile, error) {
	var profile Profile
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&profile); err != nil {
		return Profile{}, fmt.Errorf("deployprofile: JSON: %w", err)
	}
	if decoder.Decode(new(json.RawMessage)) != io.EOF {
		return Profile{}, invalid("JSON", "expected one object")
	}
	if err := profile.Validate(); err != nil {
		return Profile{}, err
	}
	return profile, nil
}

func invalid(field, reason string) error {
	return fmt.Errorf("deployprofile: %s: %s", field, reason)
}

func (p Profile) Validate() error {
	if p.Schema != 1 {
		return invalid("schema", "must be 1")
	}
	switch p.Name {
	case "cn", "global", "team", "oss":
	default:
		return invalid("name", "must be cn, global, team or oss")
	}
	switch p.Region {
	case "cn", "global", "private":
	default:
		return invalid("region", "must be cn, global or private")
	}
	urls := []struct{ field, value string }{
		{"daemon.releaseBase", p.Daemon.ReleaseBase},
		{"daemon.runtimeMirrorBase", p.Daemon.RuntimeMirrorBase},
		{"daemon.keytailApiBase", p.Daemon.KeytailAPIBase},
		{"relay.siteUrl", p.Relay.SiteURL},
		{"relay.webAppBaseUrl", p.Relay.WebAppBaseURL},
		{"relay.accountBaseUrl", p.Relay.AccountBaseURL},
		{"relay.teamBundleDownloadBase", p.Relay.TeamBundleDownloadBase},
		{"relay.teamBundleOrigin", p.Relay.TeamBundleOrigin},
	}
	for _, entry := range urls {
		if err := validateURL(entry.field, entry.value); err != nil {
			return err
		}
	}
	if strings.HasSuffix(p.Daemon.ReleaseBase, "/") {
		return invalid("daemon.releaseBase", "must not end with /")
	}
	if p.Daemon.ReleaseBase != "" && p.Daemon.ReleasePublicKey == "" {
		return invalid("daemon.releasePublicKey", "required with releaseBase")
	}
	if p.Daemon.ReleasePublicKey != "" {
		key, err := base64.StdEncoding.DecodeString(p.Daemon.ReleasePublicKey)
		if err != nil || len(key) != ed25519.PublicKeySize {
			return invalid("daemon.releasePublicKey", "must be a base64-encoded 32-byte Ed25519 public key")
		}
	}
	if p.Daemon.RuntimeMirrorBase != "" && !strings.HasSuffix(p.Daemon.RuntimeMirrorBase, "/") {
		return invalid("daemon.runtimeMirrorBase", "must end with /")
	}
	for _, suffix := range p.Daemon.TrustedMCPHostSuffixes {
		if !strings.HasPrefix(suffix, ".") || len(suffix) == 1 {
			return invalid("daemon.trustedMcpHostSuffixes", "each suffix must start with a dot")
		}
	}
	if p.Region != "private" && (len(p.Relay.SSHEgressCIDRs) < 1 || len(p.Relay.SSHEgressCIDRs) > 4) {
		return invalid("relay.sshEgressCidrs", "must contain 1–4 IPv4 CIDRs")
	}
	for _, cidr := range p.Relay.SSHEgressCIDRs {
		ip, network, err := net.ParseCIDR(cidr)
		if err != nil || ip.To4() == nil || len(network.Mask) != net.IPv4len {
			return invalid("relay.sshEgressCidrs", "must contain IPv4 CIDRs")
		}
	}
	if locale := p.Relay.DefaultLocale; locale != "" && locale != "zh" && locale != "en" {
		return invalid("relay.defaultLocale", "must be zh or en")
	}
	if err := validateWeb(p.Web); err != nil {
		return err
	}
	return p.validateArtifactPolicy()
}

func validateURL(field, value string) error {
	if value == "" {
		return nil
	}
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(value, "?#") {
		return invalid(field, "must be an HTTPS URL without credentials, query or fragment")
	}
	return nil
}

func validateWeb(raw json.RawMessage) error {
	var web map[string]json.RawMessage
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &web); err != nil || web == nil {
			return invalid("web", "must be a JSON object")
		}
	}
	for key, value := range web {
		field := "web." + key
		switch key {
		case "siteUrl", "accountBaseUrl", "ecosystemMcpUrl", "ecosystemMcpGuideUrl", "selectModelBase", "confirmOrigin",
			"zhaoyeDownloadUrl", "zhaoyeIosUrl", "zhaoyeAndroidUrl", "zhaoyeApkUrl":
			var link string
			if err := json.Unmarshal(value, &link); err != nil {
				return invalid(field, "must be a URL string")
			}
			if err := validateURL(field, link); err != nil {
				return err
			}
		case "ecoUrls":
			var links map[string]string
			if err := json.Unmarshal(value, &links); err != nil {
				return invalid(field, "must contain URL strings")
			}
			for name, link := range links {
				if err := validateURL(field+"."+name, link); err != nil {
					return err
				}
			}
		case "docLinks":
			var links struct {
				Connect struct{ Zh, En string } `json:"connect"`
			}
			decoder := json.NewDecoder(bytes.NewReader(value))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&links); err != nil {
				return invalid(field, "must contain only connect.zh and connect.en URL strings")
			}
			if err := validateURL(field+".connect.zh", links.Connect.Zh); err != nil {
				return err
			}
			if err := validateURL(field+".connect.en", links.Connect.En); err != nil {
				return err
			}
		case "fallbackLocale":
			var locale string
			if err := json.Unmarshal(value, &locale); err != nil || (locale != "zh" && locale != "en") {
				return invalid(field, "must be zh or en")
			}
		case "notifyLinkDomains", "icpBeian", "policeBeian", "policeBeianCode", "mlpsLevel", "speechEnabled", "contactEmail":
		default:
			return invalid(field, "unknown key")
		}
	}
	return nil
}

func (p Profile) validateArtifactPolicy() error {
	if len(p.ArtifactForbid) == 0 {
		return nil
	}
	forbidden := p.ArtifactForbid
	var settings map[string]json.RawMessage
	if err := json.Unmarshal([]byte(p.Compact()), &settings); err != nil {
		return invalid("JSON", "cannot serialize profile")
	}
	delete(settings, "artifactForbid")
	encoded, err := json.Marshal(settings)
	if err != nil {
		return invalid("JSON", "cannot serialize profile")
	}
	contents := strings.ToLower(string(encoded))
	for _, term := range forbidden {
		if strings.Contains(contents, strings.ToLower(term)) {
			return invalid("artifactForbid", fmt.Sprintf("profile contains %q", term))
		}
	}
	return nil
}

// Compact serializes a validated profile for use in Go linker flags.
func (p Profile) Compact() string {
	if len(p.Web) == 0 {
		p.Web = json.RawMessage("{}")
	}
	data, _ := json.Marshal(p)
	return string(data)
}

func (p Profile) Env() []string {
	r := p.Relay
	if r.SiteURL == "" && r.WebAppBaseURL == "" && r.AccountBaseURL == "" &&
		r.TeamBundleDownloadBase == "" && r.TeamBundleOrigin == "" && r.TunnelDomain == "" &&
		len(r.SSHEgressCIDRs) == 0 && r.DefaultLocale == "" && !r.PushEnabled {
		return nil
	}
	values := map[string]string{
		"KITE_RELAY_REGION":                    p.Region,
		"KITE_RELAY_INSTALL_BASE_URL":          r.SiteURL,
		"KITE_RELAY_WEB_APP_BASE_URL":          r.WebAppBaseURL,
		"KITE_RELAY_WEB_ORIGINS":               r.WebAppBaseURL,
		"KITE_RELAY_ACCOUNT_BASE_URL":          r.AccountBaseURL,
		"KITE_RELAY_ACCOUNT_ISSUER":            r.AccountBaseURL,
		"KITE_RELAY_DAEMON_RELEASE_BASE":       p.Daemon.ReleaseBase,
		"KITE_RELAY_TEAM_BUNDLE_DOWNLOAD_BASE": r.TeamBundleDownloadBase,
		"KITE_RELAY_TEAM_BUNDLE_OSS_ORIGIN":    r.TeamBundleOrigin,
		"KITE_RELAY_TUNNEL_DOMAIN":             r.TunnelDomain,
		"KITE_RELAY_SSH_EGRESS_CIDRS":          strings.Join(r.SSHEgressCIDRs, ","),
		"KITE_RELAY_DEFAULT_LOCALE":            r.DefaultLocale,
		"KITE_RELAY_PUSH_ENABLE":               strconv.FormatBool(r.PushEnabled),
	}
	if r.AccountBaseURL != "" {
		values["KITE_RELAY_ACCOUNT_JWKS_URL"] = strings.TrimRight(r.AccountBaseURL, "/") + "/v1/auth/jwks"
	}
	var env []string
	for key, value := range values {
		if value != "" {
			env = append(env, key+"="+value)
		}
	}
	sort.Strings(env)
	return env
}
