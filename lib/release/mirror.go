package release

import (
	"net/http"
	"net/url"
	"strings"
)

// MirrorBase accepts HTTPS download bases without credentials, queries or fragments.
func MirrorBase(raw string) (base string, ok bool) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.ForceQuery || u.RawQuery != "" || strings.Contains(raw, "#") {
		return "", false
	}
	return strings.TrimRight(raw, "/"), true
}

func IsOSSReleaseBase(raw string) bool {
	base, ok := MirrorBase(raw)
	if !ok {
		return false
	}
	u, _ := url.Parse(base)
	return strings.EqualFold(u.Hostname(), "github.com") && u.Path == "/lumenlanai/kite/releases"
}

func SameOriginRedirect(origin *url.URL) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 || req.URL.Scheme != origin.Scheme || !strings.EqualFold(req.URL.Host, origin.Host) {
			return http.ErrUseLastResponse
		}
		return nil
	}
}
