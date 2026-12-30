package relay

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// Application change notices. A committed change queues one notice for its
// owner; a sender reads the live grants, computes the installs allowed to know
// and tells the owner's web connections. The frame only says what topic
// changed; the application reads again through the tools, each of which checks
// permission once more.
//
// appNews.mu is a layer-6 leaf lock: it guards the in-memory queue only and is
// never held across a database read, a network write or another lock.
const (
	appNewsSenders    = 4
	appNewsQueueLimit = 2048
	appNewsTimeout    = 3 * time.Second
)

// appNewsTopics is the permission set that may know about each topic.
var appNewsTopics = map[string][]string{
	"debug":     {"debug_manage"},
	"container": {"container_manage"},
	"action":    {"action_manage", "action_files_manage", "action_insights"},
	"decision":  {"action_manage"},
	"fleet":     {"debug_manage", "container_manage", "dispatch_policy_manage", "action_manage"},
}

// appEventAllPermissions is every permission that opens at least one topic. A
// missed notice asks the page to read every topic again.
var appEventAllPermissions = []string{
	"debug_manage", "container_manage", "dispatch_policy_manage",
	"action_manage", "action_files_manage", "action_insights",
}

type appNews struct {
	mu      sync.Mutex
	items   map[string]*appNewsItem // queued or being sent
	queue   []string
	missed  map[string]bool // owners with at least one dropped change
	senders int
	wg      sync.WaitGroup
}

type appNewsItem struct {
	owner, topic, id string
	sending, again   bool
}

func appNewsKey(owner, topic, id string) string {
	return owner + "\x00" + topic + "\x00" + id
}

// announceFleetChange tells owner's applications that a machine came online,
// went offline or changed capabilities. Heartbeats never call this.
func (a *App) announceFleetChange(owner, machineID string) {
	if a == nil || machineID == "" {
		return
	}
	if owner == "" && a.authn != nil {
		if who, ok, err := lookupMachineOwner(a.authn, machineID); err == nil && ok {
			owner = who
		}
	}
	if owner != "" {
		a.announceAppEvent(owner, "fleet", machineID)
	}
}

// announceAppEvent queues a change notice for owner. It only enqueues and
// returns; senders do the database read and the network write.
func (a *App) announceAppEvent(owner, topic, id string) {
	if a == nil || a.hub == nil || owner == "" || appNewsTopics[topic] == nil {
		return
	}
	n := &a.appNews
	key := appNewsKey(owner, topic, id)
	start := false
	n.mu.Lock()
	if item, known := n.items[key]; known {
		// Merged while waiting; only a change arriving during send asks for
		// one more send so the later state is not lost.
		if item.sending {
			item.again = true
		}
		n.mu.Unlock()
		return
	}
	if len(n.queue) >= appNewsQueueLimit {
		if n.missed == nil {
			n.missed = map[string]bool{}
		}
		n.missed[owner] = true
		n.mu.Unlock()
		return
	}
	if n.items == nil {
		n.items = map[string]*appNewsItem{}
	}
	n.items[key] = &appNewsItem{owner: owner, topic: topic, id: id}
	n.queue = append(n.queue, key)
	if n.senders < appNewsSenders {
		n.senders++
		start = true
	}
	n.mu.Unlock()
	if start {
		n.wg.Go(func() { a.sendAppNews(a.backgroundParent()) })
	}
}

// startAppNewsSender makes sure another sender goroutine is running when
// fewer than the limit exist. The queue itself stays untouched.
func (a *App) startAppNewsSender() {
	if a == nil || a.hub == nil {
		return
	}
	n := &a.appNews
	n.mu.Lock()
	if n.senders >= appNewsSenders {
		n.mu.Unlock()
		return
	}
	n.senders++
	n.mu.Unlock()
	n.wg.Go(func() { a.sendAppNews(a.backgroundParent()) })
}

// sendAppNews drains missed owners and the queue; it ends when both are empty
// or the context ends.
func (a *App) sendAppNews(ctx context.Context) {
	n := &a.appNews
	n.mu.Lock()
	defer n.mu.Unlock()
	for ctx.Err() == nil {
		if owner, ok := popAppNewsMissedLocked(n); ok {
			n.mu.Unlock()
			a.publishAppEventMissed(ctx, owner)
			n.mu.Lock()
			continue
		}
		if len(n.queue) == 0 {
			break
		}
		key := n.queue[0]
		n.queue = n.queue[1:]
		item := n.items[key]
		if item == nil {
			continue
		}
		item.sending, item.again = true, false
		n.mu.Unlock()
		a.publishAppEvent(ctx, item.owner, item.topic, item.id)
		n.mu.Lock()
		if item.again && ctx.Err() == nil {
			item.sending, item.again = false, false
			n.queue = append(n.queue, key)
			continue
		}
		delete(n.items, key)
	}
	n.senders--
}

func popAppNewsMissedLocked(n *appNews) (string, bool) {
	for owner := range n.missed {
		delete(n.missed, owner)
		return owner, true
	}
	return "", false
}

// appEventListening reports whether owner has a web or app connection that
// declared CapAppEventsV1. Without one nothing is read from the database.
func (a *App) appEventListening(owner string) bool {
	if a.hub == nil {
		return false
	}
	for _, c := range a.hub.snapshotWebs() {
		if appEventConnAllowed(c, owner) {
			return true
		}
	}
	return false
}

func appEventConnAllowed(c *wsConn, owner string) bool {
	return c.appEventsCap && c.actor == owner && (c.userWeb || c.decisionApp)
}

// publishAppEvent computes the installs allowed to see this topic right now
// and sends one app.event frame to the owner's listening connections. The
// list is never cached: taking a permission back removes the install from the
// very next send.
func (a *App) publishAppEvent(ctx context.Context, owner, topic, id string) {
	if !a.appEventListening(owner) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, appNewsTimeout)
	defer cancel()
	installs, err := a.appInstallsAllowed(ctx, owner, appNewsTopics[topic])
	if err != nil {
		a.log.Warn("relay: 应用事件读授权失败", zap.String("topic", topic))
		return
	}
	if len(installs) == 0 {
		return
	}
	frame, err := wire.NewFrame(wire.TypeAppEvent, wire.AppEvent{Topic: topic, ID: id, Installs: installs})
	if err != nil {
		return
	}
	a.hub.BroadcastFilteredConn(frame, func(c *wsConn) bool { return appEventConnAllowed(c, owner) })
}

// publishAppEventMissed tells every allowed application of owner that a
// change was dropped and all topics should be read again.
func (a *App) publishAppEventMissed(ctx context.Context, owner string) {
	if !a.appEventListening(owner) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, appNewsTimeout)
	defer cancel()
	installs, err := a.appInstallsAllowed(ctx, owner, appEventAllPermissions)
	if err != nil {
		a.log.Warn("relay: 应用遗漏事件读授权失败")
		return
	}
	if len(installs) == 0 {
		return
	}
	frame, err := wire.NewFrame(wire.TypeAppEvent, wire.AppEvent{Installs: installs, Missed: true})
	if err != nil {
		return
	}
	a.hub.BroadcastFilteredConn(frame, func(c *wsConn) bool { return appEventConnAllowed(c, owner) })
}

// appInstallsAllowed lists the owner's installed applications that are allowed
// to see a change of one of permissions. Every call reads the current grants.
func (a *App) appInstallsAllowed(ctx context.Context, owner string, permissions []string) ([]string, error) {
	return a.appInstallsMatching(ctx, owner, func(install addonInstall) (bool, error) {
		for _, permission := range permissions {
			allowed, err := a.appPermissionAllowed(ctx, owner, install.ID, permission)
			if err != nil {
				return false, err
			}
			if allowed {
				return true, nil
			}
		}
		return false, nil
	})
}

// appInstallsMatching walks the scopes visible to owner and collects the
// visible app installs accepted by allow. Both flowRunInstalls and app events
// use this so the two share one rule for scope, service visibility and live
// authorization.
func (a *App) appInstallsMatching(ctx context.Context, owner string, allow func(addonInstall) (bool, error)) ([]string, error) {
	if a.addons.db == nil || a.mcp == nil {
		return nil, nil
	}
	policy, err := a.mcpScopeFor(ctx, owner)
	if err != nil {
		return nil, err
	}
	scopes := [][2]string{{"user", owner}}
	if policy.Active {
		scopes = append(scopes, [2]string{"team", policy.TeamID}, [2]string{"org", "org"})
	}
	var out []string
	for _, scope := range scopes {
		installs, err := a.addons.listScope(ctx, wire.MCPSource(scope[0]), scope[1])
		if err != nil {
			return nil, err
		}
		for _, install := range installs {
			manifest, err := install.manifest()
			if err != nil || manifest.App == nil {
				continue
			}
			service, err := a.mcp.store.serviceForAddon(ctx, install.ID)
			if errors.Is(err, sql.ErrNoRows) || err == nil && !mcpServiceVisible(service, owner, policy) {
				continue
			}
			if err != nil {
				return nil, err
			}
			sees, err := allow(install)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if sees {
				out = append(out, install.ID)
			}
		}
	}
	return out, nil
}
