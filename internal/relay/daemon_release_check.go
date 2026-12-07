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
	key     ed25519.PublicKey
	base    string
	client  *http.Client
	now     func() time.Time
	mu      sync.Mutex
	targets map[string]*daemonReleaseVersion
}

func newDaemonReleaseCheck(key ed25519.PublicKey, rawBase string, versions []string, now func() time.Time) *daemonReleaseCheck {
	base, ok := release.MirrorBase(rawBase)
	check := &daemonReleaseCheck{
		key: key, base: strings.TrimRight(strings.TrimSpace(rawBase), "/"), now: now,
		targets: make(map[string]*daemonReleaseVersion, len(versions)),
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
	check := a.daemonRelease
	if check == nil {
		return
	}
	verified := false
	for version, target := range check.targets {
		if ctx.Err() != nil {
			break
		}
		check.mu.Lock()
		due := !target.inFlight && target.state != daemonReleaseVerified && !target.nextAt.After(check.now())
		if due {
			target.inFlight = true
		}
		check.mu.Unlock()
		if !due {
			continue
		}
		manifestURL := check.base + "/download/" + url.PathEscape(version) + "/manifest.json"
		failure := check.verify(ctx, manifestURL, version)

		check.mu.Lock()
		target.inFlight = false
		target.attempts++
		logResult := false
		switch {
		case failure.code == "":
			target.state = daemonReleaseVerified
			logResult, verified = true, true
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
			a.logDaemonRelease(version, manifestURL, failure)
		}
	}
	if verified {
		a.broadcastFleet()
		for _, machine := range a.registry.List() {
			if machine.Online {
				a.maybeDispatchDeferredUpgrade(machine.ID)
			}
		}
	}
}

func (check *daemonReleaseCheck) verify(ctx context.Context, manifestURL, version string) daemonReleaseFailure {
	if check.client == nil {
		return daemonReleaseFailure{code: "bad_address"}
	}
	raw, failure := check.fetch(ctx, manifestURL, 1<<20)
	if failure.code != "" {
		return failure
	}
	sig, failure := check.fetch(ctx, manifestURL+".sig", 64<<10)
	if failure.code != "" {
		return failure
	}
	if err := release.VerifyBytes(check.key, raw, sig); err != nil {
		return daemonReleaseFailure{code: "bad_signature"}
	}
	manifest, err := release.ParseManifest(raw)
	if err != nil {
		return daemonReleaseFailure{code: "parse_failed"}
	}
	if manifest.Version != version {
		return daemonReleaseFailure{code: "version_mismatch"}
	}
	return daemonReleaseFailure{}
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

func (a *App) logDaemonRelease(version, manifestURL string, failure daemonReleaseFailure) {
	params := agenttext.P{"version": version, "url": manifestURL}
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
		if u, err := url.Parse(a.daemonRelease.base); err == nil && u.Hostname() != "" {
			params["base"] = (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
		}
	}
	reason := zap.String("reason", failure.code)
	a.log.Warn(agenttext.T(agenttext.ZH, key, params), reason)
	a.log.Warn(agenttext.T(agenttext.EN, key, params), reason)
}

func (a *App) daemonReleaseJob(budget schedule.Budget) schedule.Job {
	job := sbSpec("sb.release.daemon_check", time.Minute, budget, func(context.Context) (bool, error) {
		check := a.daemonRelease
		if check == nil {
			return false, nil
		}
		check.mu.Lock()
		defer check.mu.Unlock()
		for _, target := range check.targets {
			if target.state != daemonReleaseVerified {
				return true, nil
			}
		}
		return false, nil
	}, sbWork(a.checkDaemonReleases))
	job.Spec.FixedInterval = true
	job.Spec.IdleMax = time.Minute
	job.Spec.Timeout = 2 * time.Minute
	return job
}
