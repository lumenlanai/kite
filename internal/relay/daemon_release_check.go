package relay

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/lib/release"
	"github.com/lumenlanai/kite/relay/schedule"
)

type daemonReleaseState uint8

const (
	daemonReleaseChecking daemonReleaseState = iota
	daemonReleaseUnverified
	daemonReleaseVerified
)

type daemonReleaseFailure struct {
	code   string
	status int
}

type daemonReleaseVersion struct {
	state    daemonReleaseState
	attempts int
	nextAt   time.Time
	reason   daemonReleaseFailure
	inFlight bool
}

type daemonReleaseCheck struct {
	key      ed25519.PublicKey
	base     string
	client   *http.Client
	now      func() time.Time
	mu       sync.Mutex
	targets  map[string]*daemonReleaseVersion
	verified map[string]*release.Manifest
	latest   *release.Manifest
}

const latestDaemonRelease = "latest"

func newDaemonReleaseCheck(key ed25519.PublicKey, rawBase string, versions []string, now func() time.Time) *daemonReleaseCheck {
	base, ok := release.MirrorBase(rawBase)
	check := &daemonReleaseCheck{
		key: key, base: strings.TrimRight(strings.TrimSpace(rawBase), "/"), now: now,
		targets:  make(map[string]*daemonReleaseVersion, len(versions)),
		verified: make(map[string]*release.Manifest),
	}
	if ok {
		check.base = base
		check.client = &http.Client{Timeout: 10 * time.Second}
		if !release.IsOSSReleaseBase(base) {
			origin, _ := url.Parse(base)
			check.client.CheckRedirect = release.SameOriginRedirect(origin)
		}
	}
	for _, version := range versions {
		if version != "" {
			check.targets[version] = &daemonReleaseVersion{}
		}
	}
	return check
}

func (a *App) daemonReleaseVerified(version string) bool {
	check := a.daemonRelease
	if check == nil || version == "" {
		return true
	}
	check.mu.Lock()
	defer check.mu.Unlock()
	target := check.targets[version]
	return target != nil && target.state == daemonReleaseVerified
}

func (a *App) daemonReleaseChecking(version string) bool {
	check := a.daemonRelease
	if check == nil {
		return false
	}
	check.mu.Lock()
	defer check.mu.Unlock()
	target := check.targets[version]
	return target != nil && target.state == daemonReleaseChecking
}

func (a *App) checkDaemonReleases(ctx context.Context) {
	if a.refreshReleases(ctx, a.daemonRelease) {
		a.wakeRestrictedDaemons()
		a.broadcastFleet()
		for _, machine := range a.registry.List() {
			if machine.Online {
				a.wakeUpgrade(machine.ID)
			}
		}
	}
	a.refreshReleases(ctx, a.installRelease)
}

// refreshReleases checks what is due and reports whether anything newly verified.
func (a *App) refreshReleases(ctx context.Context, check *daemonReleaseCheck) bool {
	if check == nil {
		return false
	}
	verified := false
	for version, target := range check.targets {
		if ctx.Err() != nil {
			break
		}
		check.mu.Lock()
		due := !target.inFlight && (version == latestDaemonRelease || target.state != daemonReleaseVerified) && !target.nextAt.After(check.now())
		if due {
			target.inFlight = true
		}
		check.mu.Unlock()
		if !due {
			continue
		}
		manifestURL := check.base + "/download/" + url.PathEscape(version) + "/manifest.json"
		if version == latestDaemonRelease {
			manifestURL = check.base + "/latest/download/manifest.json"
		}
		manifest, failure := check.verify(ctx, manifestURL, version)
		var via *release.Manifest
		if manifest != nil && version == latestDaemonRelease && manifest.DataVia != "" {
			check.mu.Lock()
			via = check.verified[manifest.DataVia]
			check.mu.Unlock()
			if via == nil {
				viaURL := check.base + "/download/" + url.PathEscape(manifest.DataVia) + "/manifest.json"
				var viaFailure daemonReleaseFailure
				via, viaFailure = check.verify(ctx, viaURL, manifest.DataVia)
				if viaFailure.code != "" {
					a.logDaemonRelease(check, manifest.DataVia, viaURL, viaFailure)
				}
			}
		}

		check.mu.Lock()
		target.inFlight = false
		target.attempts++
		logResult := false
		switch {
		case failure.code == "":
			logResult = target.state != daemonReleaseVerified
			target.state = daemonReleaseVerified
			target.attempts = 0
			if version == latestDaemonRelease {
				newLatest := check.latest == nil || check.latest.Version != manifest.Version || check.latest.DataVia != manifest.DataVia
				logResult = logResult || newLatest
				verified = verified || newLatest || via != nil && check.verified[via.Version] == nil
				check.latest = manifest
				target.nextAt = check.now().Add(time.Minute)
				if via != nil {
					check.verified[via.Version] = via
				}
			} else {
				verified = verified || logResult
			}
			check.verified[manifest.Version] = manifest
		case target.attempts < 4:
			target.nextAt = check.now().Add(time.Minute)
		default:
			logResult = target.state != daemonReleaseUnverified || target.reason != failure
			target.state = daemonReleaseUnverified
			target.nextAt = check.now().Add(10 * time.Minute)
		}
		target.reason = failure
		check.mu.Unlock()
		if logResult {
			a.logDaemonRelease(check, version, manifestURL, failure)
		}
	}
	return verified
}

func (check *daemonReleaseCheck) verify(ctx context.Context, manifestURL, version string) (*release.Manifest, daemonReleaseFailure) {
	if check.client == nil {
		return nil, daemonReleaseFailure{code: "bad_address"}
	}
	raw, failure := check.fetch(ctx, manifestURL, 1<<20)
	if failure.code != "" {
		return nil, failure
	}
	sig, failure := check.fetch(ctx, manifestURL+".sig", 64<<10)
	if failure.code != "" {
		return nil, failure
	}
	if err := release.VerifyBytes(check.key, raw, sig); err != nil {
		return nil, daemonReleaseFailure{code: "bad_signature"}
	}
	manifest, err := release.ParseManifest(raw)
	if err != nil {
		return nil, daemonReleaseFailure{code: "parse_failed"}
	}
	if (version == latestDaemonRelease && !release.IsStable(manifest.Version)) || (version != latestDaemonRelease && manifest.Version != version) {
		return nil, daemonReleaseFailure{code: "version_mismatch"}
	}
	return manifest, daemonReleaseFailure{}
}

func (check *daemonReleaseCheck) fetch(ctx context.Context, address string, limit int64) ([]byte, daemonReleaseFailure) {
	fail := daemonReleaseFailure{code: "fetch_failed"}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, fail
	}
	resp, err := check.client.Do(req)
	if err != nil {
		return nil, fail
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fail.status = resp.StatusCode
		return nil, fail
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil, fail
	}
	return raw, daemonReleaseFailure{}
}

func (a *App) logDaemonRelease(check *daemonReleaseCheck, version, manifestURL string, failure daemonReleaseFailure) {
	params := agenttext.P{"version": version, "url": manifestURL}
	// The site-key check only serves first installs; it says nothing about updates.
	if check != a.daemonRelease {
		if failure.code != "" {
			// The configured address may carry credentials, so no address is logged.
			for _, locale := range []agenttext.Locale{agenttext.ZH, agenttext.EN} {
				a.log.Warn(agenttext.T(locale, "relay.install_release.unverified", params), zap.String("reason", failure.code))
			}
		}
		return
	}
	switch failure.code {
	case "":
		a.log.Info(agenttext.T(agenttext.ZH, "relay.daemon_release.verified", params))
		a.log.Info(agenttext.T(agenttext.EN, "relay.daemon_release.verified", params))
		return
	case "fetch_failed":
		reason := zap.String("reason", failure.code)
		for _, locale := range []agenttext.Locale{agenttext.ZH, agenttext.EN} {
			if failure.status == 0 {
				params["status"] = agenttext.T(locale, "relay.daemon_release.no_connection", nil)
			} else {
				params["status"] = fmt.Sprintf("HTTP %d", failure.status)
			}
			a.log.Warn(agenttext.T(locale, "relay.daemon_release.unverified_fetch", params), reason)
		}
		return
	}
	key := "relay.daemon_release.unverified_files"
	if failure.code == "bad_address" {
		key = "relay.daemon_release.unverified_address"
		// An invalid URL may contain credentials, including query parameters.
		params["base"] = "<invalid URL>"
		if u, err := url.Parse(check.base); err == nil && u.Hostname() != "" {
			params["base"] = (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
		}
	}
	reason := zap.String("reason", failure.code)
	a.log.Warn(agenttext.T(agenttext.ZH, key, params), reason)
	a.log.Warn(agenttext.T(agenttext.EN, key, params), reason)
}

func (check *daemonReleaseCheck) pending() bool {
	if check == nil {
		return false
	}
	check.mu.Lock()
	defer check.mu.Unlock()
	for version, target := range check.targets {
		if target.state != daemonReleaseVerified || (version == latestDaemonRelease && !target.nextAt.After(check.now())) {
			return true
		}
	}
	return false
}

func (a *App) daemonReleaseJob(budget schedule.Budget) schedule.Job {
	job := sbSpec("sb.release.daemon_check", time.Minute, budget, func(context.Context) (bool, error) {
		return a.daemonRelease.pending() || a.installRelease.pending(), nil
	}, sbWork(a.checkDaemonReleases))
	job.Spec.FixedInterval = true
	job.Spec.IdleMax = time.Minute
	job.Spec.Timeout = 2 * time.Minute
	return job
}
