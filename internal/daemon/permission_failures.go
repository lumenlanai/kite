package daemon

import (
	"strings"
	"time"
)

type permissionFailureKind string

const (
	permissionPreflightFailure permissionFailureKind = "preflight"
	permissionRefused          permissionFailureKind = "refused"
	permissionEarlyExit        permissionFailureKind = "early_exit"
)

type permissionStartFailure struct {
	Kind  permissionFailureKind `json:"kind"`
	Until time.Time             `json:"until,omitzero"`
}

type permissionStartFailures struct {
	cache        *agentModelsCache
	changed      func()
	fingerprint  string
	sandboxFS    *sandboxFS
	sandboxProbe func(string) (string, sandboxDetection, bool)
}

func (f permissionStartFailures) withSandbox(fingerprint string) permissionStartFailures {
	f.fingerprint = fingerprint
	return f
}

func (f permissionStartFailures) key(version, mode string) string {
	key := version + "/" + mode
	if f.fingerprint != "" {
		key += "/" + f.fingerprint
	}
	return key
}

func permissionCLIVersion(value string) string {
	if version := launchSemver.FindString(value); version != "" {
		return "v" + version
	}
	return ""
}

func (f permissionStartFailures) skip(agent, version, mode string) bool {
	if f.cache == nil || version == "" {
		return false
	}
	f.cache.mu.Lock()
	defer f.cache.mu.Unlock()
	value, ok := f.cache.data.Agents[agent].PermissionFailures[f.key(version, mode)]
	return ok && (value.Until.IsZero() || time.Now().Before(value.Until))
}

func (f permissionStartFailures) refused(agent, version, mode string) bool {
	f.cache.mu.Lock()
	defer f.cache.mu.Unlock()
	return f.cache.data.Agents[agent].PermissionFailures[f.key(version, mode)].Kind == permissionRefused
}

func (f permissionStartFailures) record(agent, version, mode string, kind permissionFailureKind) {
	if f.cache == nil || version == "" {
		return
	}
	entry := permissionStartFailure{Kind: kind}
	switch kind {
	case permissionPreflightFailure:
		entry.Until = time.Now().Add(10 * time.Minute)
	case permissionEarlyExit:
		entry.Until = time.Now().Add(24 * time.Hour)
	}
	f.update(agent, version, mode, &entry)
}

func (f permissionStartFailures) clearRefused(agent, version, mode string) {
	if f.cache != nil && version != "" {
		f.update(agent, version, mode, nil)
	}
}

func (f permissionStartFailures) update(agent, version, mode string, entry *permissionStartFailure) {
	cache := f.cache
	key := f.key(version, mode)
	cache.mu.Lock()
	rec := cache.data.Agents[agent]
	old := rec.PermissionFailures[key]
	changed := false
	if entry == nil {
		if old.Kind == permissionRefused {
			delete(rec.PermissionFailures, key)
			changed = true
		}
	} else if old.Kind != entry.Kind || !old.Until.IsZero() && !time.Now().Before(old.Until) {
		if rec.PermissionFailures == nil {
			rec.PermissionFailures = make(map[string]permissionStartFailure)
		}
		for stored := range rec.PermissionFailures {
			if !strings.HasPrefix(stored, version+"/") {
				delete(rec.PermissionFailures, stored)
			}
		}
		rec.PermissionFailures[key] = *entry
		changed = true
	}
	if changed {
		cache.data.Agents[agent] = rec
		_ = cache.flushLocked()
	}
	cache.mu.Unlock()
	if changed && f.changed != nil {
		f.changed()
	}
}
