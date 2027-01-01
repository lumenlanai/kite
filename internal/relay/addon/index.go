package addon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/lumenlanai/kite/internal/addonsig"
)

type Index struct {
	GeneratedAt time.Time      `json:"generatedAt"`
	Plugins     []Release      `json:"plugins"`
	Builtin     []Builtin      `json:"builtin"`
	Reserved    []ReservedName `json:"reserved"`
	Revocations []Revocation   `json:"revoked"`
	// SHA256 is the digest of the signed index.json bytes.
	SHA256 string `json:"-"`
	// summaries and icons are built by SetSummaries and only read afterwards.
	summaries map[[2]string]Summary
	icons     map[string]IconRef
}

type ReservedName struct {
	Name       string `json:"name"`
	ToolPrefix string `json:"toolPrefix"`
}

type Release struct {
	Name           string     `json:"name"`
	Version        string     `json:"version"`
	Protocol       string     `json:"protocol"`
	MinCore        string     `json:"minCore,omitempty"`
	Source         string     `json:"source"`
	ManifestSHA256 string     `json:"manifestSha256"`
	Artifacts      []Artifact `json:"artifacts"`
	// App is nil when the directory does not say, which is not the same as no.
	App            *bool    `json:"app,omitempty"`
	FileExtensions []string `json:"fileExtensions,omitempty"`
	NotifyEvents   []string `json:"notifyEvents,omitempty"`
}

type Artifact struct {
	Platform string `json:"platform"`
	URL      string `json:"url"`
	SHA256   string `json:"sha256"`
}

type Builtin struct {
	Name     string   `json:"name"`
	Editions []string `json:"editions"`
}

type Revocation struct {
	Name     string          `json:"name"`
	Versions []string        `json:"versions"`
	Reason   json.RawMessage `json:"reason"`
}

// FetchIndex verifies the downloaded bytes before interpreting directory data.
// A rejected release is omitted without discarding unrelated signed entries.
func FetchIndex(ctx context.Context, client *http.Client, address string, keys addonsig.KeySet) (*Index, error) {
	indexURL, err := url.Parse(address)
	if err != nil || indexURL.Scheme != "https" || indexURL.Hostname() == "" || indexURL.User != nil || indexURL.Fragment != "" {
		return nil, addonsig.ErrInvalid
	}
	if client == nil {
		client = http.DefaultClient
	}
	requestClient := directoryClient(client, indexURL)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	body, err := fetchIndexBytes(ctx, requestClient, indexURL.String(), 8<<20)
	if err != nil {
		return nil, err
	}
	sigURL := *indexURL
	sigURL.Path += ".sig"
	sigURL.RawPath = ""
	data, err := fetchIndexBytes(ctx, requestClient, sigURL.String(), 4096)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", addonsig.ErrInvalid, err)
	}
	if err := keys.VerifyEnvelope(body, data); err != nil {
		return nil, err
	}
	var document struct {
		Index
		// compat: T-26, T-33, T-38, T-39, T-43. Cores up to 0.51 read only plugins, so
		// releases they cannot install are listed here, keyed by protocol. Every supported
		// slot is read, including protocolReleases["1.6"].
		ProtocolReleases map[string][]Release `json:"protocolReleases"`
		// Read one at a time: a bad summary must not cost the directory.
		Summaries []json.RawMessage `json:"summaries"`
	}
	if err := json.Unmarshal(body, &document); err != nil {
		return nil, fmt.Errorf("decode plugin directory: %w", err)
	}
	index := document.Index
	listed := index.Plugins
	for _, protocol := range slices.Sorted(maps.Keys(document.ProtocolReleases)) {
		listed = append(listed, document.ProtocolReleases[protocol]...)
	}
	index.Plugins = acceptedReleases(listed, indexURL)
	reserved := index.Reserved[:0]
	for _, entry := range index.Reserved {
		if namePattern.MatchString(entry.Name) && prefixPattern.MatchString(entry.ToolPrefix) {
			reserved = append(reserved, entry)
		}
	}
	index.Reserved = reserved
	index.SetSummaries(document.Summaries)
	sum := sha256.Sum256(body)
	index.SHA256 = hex.EncodeToString(sum[:])
	return &index, nil
}

// directoryClient follows redirects only within the directory's origin.
func directoryClient(client *http.Client, indexURL *url.URL) *http.Client {
	bound := *client
	bound.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !sameIndexOrigin(indexURL, req.URL) || req.URL.User != nil {
			return addonsig.ErrInvalid
		}
		if client.CheckRedirect != nil {
			return client.CheckRedirect(req, via)
		}
		if len(via) >= 10 {
			return errors.New("too many plugin directory redirects")
		}
		return nil
	}
	return &bound
}

// FetchDirectoryFile reads a file the directory keeps beside its index, such as
// "details/<sha256>.json". The caller checks the digest.
func FetchDirectoryFile(ctx context.Context, client *http.Client, indexAddress, name string, limit int64) ([]byte, error) {
	indexURL, err := url.Parse(indexAddress)
	if err != nil || indexURL.Scheme != "https" || indexURL.Hostname() == "" || indexURL.User != nil {
		return nil, addonsig.ErrInvalid
	}
	if client == nil {
		client = http.DefaultClient
	}
	fileURL := *indexURL
	fileURL.Path, fileURL.RawPath, fileURL.RawQuery, fileURL.Fragment = path.Join(path.Dir(indexURL.Path), name), "", "", ""
	return fetchIndexBytes(ctx, directoryClient(client, indexURL), fileURL.String(), limit)
}

// acceptedReleases keeps the releases this core can install. A name and version
// listed more than once is ambiguous, so none of its entries is kept.
func acceptedReleases(listed []Release, indexURL *url.URL) []Release {
	count := make(map[[2]string]int, len(listed))
	for _, release := range listed {
		count[[2]string{release.Name, release.Version}]++
	}
	accepted := make([]Release, 0, len(listed))
	for _, release := range listed {
		_, supported := protocolMinor(release.Protocol)
		if supported && count[[2]string{release.Name, release.Version}] == 1 && release.valid(indexURL) {
			accepted = append(accepted, release)
		}
	}
	return accepted
}

// SetSummaries keeps the summaries that are well formed and name exactly one
// accepted release. Any other release simply has none.
func (i *Index) SetSummaries(listed []json.RawMessage) {
	read := make([]Summary, 0, len(listed))
	count := make(map[[2]string]int, len(listed))
	for _, raw := range listed {
		var required struct {
			App      *bool `json:"app"`
			Connects *bool `json:"connects"`
		}
		var summary Summary
		if json.Unmarshal(raw, &required) != nil || json.Unmarshal(raw, &summary) != nil {
			continue
		}
		count[[2]string{summary.Name, summary.Version}]++
		if required.App != nil && required.Connects != nil && summary.valid() {
			read = append(read, summary)
		}
	}
	i.summaries, i.icons = make(map[[2]string]Summary), make(map[string]IconRef)
	for _, summary := range read {
		key := [2]string{summary.Name, summary.Version}
		if _, released := i.Release(summary.Name, summary.Version); !released || count[key] != 1 {
			continue
		}
		i.summaries[key] = summary
		if summary.Icon != nil {
			i.icons[summary.Icon.SHA256] = *summary.Icon
		}
	}
}

func (s Summary) valid() bool {
	if s.DisplayName.ZH == "" || s.DisplayName.EN == "" || !validSHA256(s.DetailSHA256) ||
		s.Category != "ops" && s.Category != "product" && s.Category != "other" ||
		s.OpsSource != "" && s.OpsSource != "official" && s.OpsSource != "kite" ||
		s.Icon != nil && (!validSHA256(s.Icon.SHA256) || s.Icon.Type != "image/svg+xml" && s.Icon.Type != "image/png") {
		return false
	}
	return !slices.ContainsFunc(s.FileExtensions, func(ext string) bool { return !extensionPattern.MatchString(ext) })
}

func (i *Index) Summary(name, version string) (Summary, bool) {
	summary, found := i.summaries[[2]string{name, version}]
	return summary, found
}

// Icon finds an icon this directory names.
func (i *Index) Icon(sha256 string) (IconRef, bool) {
	icon, found := i.icons[sha256]
	return icon, found
}

func (i *Index) Release(name, version string) (Release, bool) {
	for _, release := range i.Plugins {
		if release.Name == name && release.Version == version {
			return release, true
		}
	}
	return Release{}, false
}

func (i *Index) Revoked(name, version string) (Revocation, bool) {
	for _, revoked := range i.Revocations {
		if revoked.Name != name {
			continue
		}
		for _, v := range revoked.Versions {
			if v == version {
				return revoked, true
			}
		}
	}
	return Revocation{}, false
}

func (r Release) valid(indexURL *url.URL) bool {
	if !namePattern.MatchString(r.Name) || len(r.Version) > 64 || !validSemver(r.Version) || !validSHA256(r.ManifestSHA256) ||
		(r.Source != "official" && r.Source != "builtin") || len(r.Artifacts) == 0 {
		return false
	}
	prefix := "/v1/packages/" + r.Name + "/" + r.Version + "/"
	platforms := make(map[string]bool)
	for _, a := range r.Artifacts {
		u, err := url.Parse(a.URL)
		if err != nil || !sameIndexOrigin(indexURL, u) || !strings.EqualFold(u.Hostname(), "plugins.lumenlan.com") ||
			(u.Port() != "" && u.Port() != "443") || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
			!validSHA256(a.SHA256) || a.Platform == "" || platforms[a.Platform] {
			return false
		}
		file, ok := strings.CutPrefix(u.Path, prefix)
		if !ok || file == "" || file == "." || file == ".." || strings.ContainsAny(file, "/\\") {
			return false
		}
		platforms[a.Platform] = true
	}
	return true
}

func sameIndexOrigin(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if u.Port() == "" && u.Scheme == "https" {
			return "443"
		}
		return u.Port()
	}
	return a.Scheme == b.Scheme && strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b)
}

func validSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func fetchIndexBytes(ctx context.Context, client *http.Client, address string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("plugin directory HTTP status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("plugin directory response exceeds size limit")
	}
	return data, nil
}
