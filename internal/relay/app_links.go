package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

// The association table says which sessions, actions and pull requests belong
// to what an application is showing. It is its own reserved state row, so
// filling it never crowds out the application's settings, and setAppLinks is
// its only writer. Keys, roles and covers are opaque to the core.
const (
	appLinksView      = "~links"
	appLinksPrefix    = "links:"
	appLinksKeys      = 32
	appLinksKeyBytes  = 8 << 10
	appLinkTextBytes  = 256
	appLinkedSessions = 40
	appLinkedActions  = 5
	appLinkedPulls    = 40
)

type appLinksDocument struct {
	Values map[string]wire.AppLinks `json:"values"`
}

func parseAppLinks(body []byte) (appLinksDocument, error) {
	var doc appLinksDocument
	if body != nil {
		if err := json.Unmarshal(body, &doc); err != nil {
			return doc, err
		}
	}
	if doc.Values == nil {
		doc.Values = map[string]wire.AppLinks{}
	}
	return doc, nil
}

func (a *App) loadAppLinks(ctx context.Context, member, installID string) (appLinksDocument, error) {
	body, err := a.addons.getAppState(ctx, member, installID, appLinksView)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return appLinksDocument{}, err
	}
	return parseAppLinks(body)
}

// setAppLinks merges one change into a key under the install row lock, so two
// writers never overwrite each other. Everything added must be the member's own.
func (a *App) setAppLinks(ctx context.Context, member, installID string, change wire.AppLinksChange) (wire.AppLinks, error) {
	if err := checkAppLinksChange(change); err != nil {
		return wire.AppLinks{}, err
	}
	install, err := a.addons.getInstall(ctx, installID)
	if errors.Is(err, sql.ErrNoRows) {
		return wire.AppLinks{}, addonProblem{Code: wire.AppErrNotFound}
	} else if err != nil {
		return wire.AppLinks{}, err
	}
	if err := a.checkAppLinkOwnership(ctx, member, change.Add); err != nil {
		return wire.AppLinks{}, err
	}
	var merged wire.AppLinks
	var size int
	err = a.addons.updateAppState(ctx, member, installID, appLinksView, time.Now(), func(body []byte) ([]byte, error) {
		doc, err := parseAppLinks(body)
		if err != nil {
			return nil, err
		}
		merged = addAppLinks(removeAppLinks(doc.Values[change.Key], change.Remove), change.Add)
		if size, err = putAppLinks(&doc, change.Key, merged); err != nil {
			return nil, err
		}
		return json.Marshal(doc)
	})
	if errors.Is(err, sql.ErrNoRows) {
		err = addonProblem{Code: wire.AppErrNotFound}
	}
	if err != nil {
		return wire.AppLinks{}, err
	}
	a.auditAppDataSet(member, install, change.Key, size)
	return merged, nil
}

// putAppLinks stores a key within the limits, dropping it once it holds
// nothing, and returns its size. Nothing is ever cleared to make room.
func putAppLinks(doc *appLinksDocument, key string, links wire.AppLinks) (int, error) {
	if len(links.Sessions)+len(links.Actions)+len(links.Pulls) == 0 {
		delete(doc.Values, key)
		return 0, nil
	}
	raw, err := json.Marshal(links)
	if err != nil {
		return 0, err
	}
	doc.Values[key] = links
	if len(doc.Values) > appLinksKeys || len(key)+len(raw) > appLinksKeyBytes || len(links.Sessions) > appLinkedSessions ||
		len(links.Actions) > appLinkedActions || len(links.Pulls) > appLinkedPulls {
		return 0, addonProblem{Code: wire.AppErrDataTooLarge}
	}
	return len(raw), nil
}

func checkAppLinksChange(change wire.AppLinksChange) error {
	invalid := addonProblem{Code: "mcp_input_invalid", Field: "links"}
	if !strings.HasPrefix(change.Key, appLinksPrefix) {
		return invalid
	}
	texts := []string{change.Key}
	for _, part := range []wire.AppLinks{change.Add, change.Remove} {
		for _, s := range part.Sessions {
			texts = append(append(append(texts, s.ID), s.Roles...), s.Covers...)
		}
		for _, action := range part.Actions {
			texts = append(texts, action.ID)
			for lane, covers := range action.Lanes {
				texts = append(append(texts, lane), covers...)
			}
		}
		for _, p := range part.Pulls {
			if p.Number <= 0 {
				return invalid
			}
			texts = append(append(texts, p.Repo), p.Covers...)
		}
	}
	for _, text := range texts {
		if strings.TrimSpace(text) == "" || len(text) > appLinkTextBytes {
			return invalid
		}
		if appDataSecret(text) {
			return addonProblem{Code: wire.AppErrSecretContent}
		}
	}
	return nil
}

// checkAppLinkOwnership refuses the whole change when one thing added is not the
// member's own. It reads before the write takes its lock.
func (a *App) checkAppLinkOwnership(ctx context.Context, member string, add wire.AppLinks) error {
	notFound := addonProblem{Code: "not_found"}
	if len(add.Sessions) > appLinkedSessions || len(add.Actions) > appLinkedActions || len(add.Pulls) > appLinkedPulls {
		return addonProblem{Code: wire.AppErrDataTooLarge}
	}
	for _, link := range add.Sessions {
		if _, ok := a.ownLinkedSession(ctx, member, link.ID); !ok {
			return notFound
		}
	}
	for _, link := range add.Actions {
		if _, ok, err := a.ownLinkedAction(ctx, member, link.ID); err != nil {
			return err
		} else if !ok {
			return notFound
		}
	}
	return nil
}

// ownLinkedSession returns a session the member started and can still open. An
// archived one that belongs to no action is the member's by who started it;
// this holds only for applications' links.
func (a *App) ownLinkedSession(ctx context.Context, member, sessionID string) (Session, bool) {
	s, found := a.sessions.Get(sessionID)
	if found {
		found = a.ownsLiveSession(member, s)
	} else {
		var err error
		s, found, err = a.sessions.GetArchived(ctx, sessionID)
		found = found && err == nil &&
			(s.TaskID == "" && s.StartedBy == member || a.archivedSessionVisibleTo(ctx, member, s))
	}
	if !found || s.EndedAt != nil && a.linkedRecordGone(ctx, sessionID) {
		return Session{}, false
	}
	return s, true
}

// linkedRecordGone reports whether the member has put the session's record in
// the recycle bin or deleted it. Unable to tell counts as gone.
func (a *App) linkedRecordGone(ctx context.Context, sessionID string) bool {
	records, ok := a.archiveRepo.(archiveRecordStore)
	if !ok {
		return false
	}
	latest, found, err := records.LatestArchiveBySession(ctx, sessionID)
	if err == nil && found {
		var kept bool
		_, kept, err = a.archiveRepo.Get(ctx, latest.ID)
		return err != nil || !kept
	}
	if err != nil {
		return true
	}
	deleted, err := records.ArchiveDeletedBySession(ctx, sessionID)
	return err != nil || deleted
}

func (a *App) ownsLiveSession(member string, s Session) bool {
	return s.StartedBy == member && a.sessionAccessibleTo(member, s.ID)
}

func (a *App) ownLinkedAction(ctx context.Context, member, taskID string) (AgentTask, bool, error) {
	if a.tasks == nil {
		return AgentTask{}, false, nil
	}
	task, found, err := a.tasks.GetTask(ctx, taskID)
	if err != nil {
		return AgentTask{}, false, err
	}
	return task, found && task.Owner == member && task.DeletedAt == nil, nil
}

// unionText appends what is not there yet, keeping the order things arrived in.
func unionText(have, more []string) []string {
	out := slices.Clone(have)
	for _, text := range more {
		if !slices.Contains(out, text) {
			out = append(out, text)
		}
	}
	return out
}

func withoutText(have, gone []string) []string {
	return slices.DeleteFunc(slices.Clone(have), func(text string) bool { return slices.Contains(gone, text) })
}

func addAppLinks(links, add wire.AppLinks) wire.AppLinks {
	for _, in := range add.Sessions {
		at := slices.IndexFunc(links.Sessions, func(s wire.AppLinkedSession) bool { return s.ID == in.ID })
		if at < 0 {
			at, links.Sessions = len(links.Sessions), append(links.Sessions, wire.AppLinkedSession{ID: in.ID})
		}
		links.Sessions[at].Roles = unionText(links.Sessions[at].Roles, in.Roles)
		links.Sessions[at].Covers = unionText(links.Sessions[at].Covers, in.Covers)
	}
	for _, in := range add.Actions {
		at := slices.IndexFunc(links.Actions, func(action wire.AppLinkedAction) bool { return action.ID == in.ID })
		if at < 0 {
			at, links.Actions = len(links.Actions), append(links.Actions, wire.AppLinkedAction{ID: in.ID})
		}
		lanes := maps.Clone(links.Actions[at].Lanes)
		for lane, covers := range in.Lanes {
			if lanes == nil {
				lanes = map[string][]string{}
			}
			lanes[lane] = unionText(lanes[lane], covers)
		}
		links.Actions[at].Lanes = lanes
	}
	for _, in := range add.Pulls {
		at := slices.IndexFunc(links.Pulls, func(p wire.AppLinkedPull) bool { return p.Repo == in.Repo && p.Number == in.Number })
		if at < 0 {
			at, links.Pulls = len(links.Pulls), append(links.Pulls, wire.AppLinkedPull{Repo: in.Repo, Number: in.Number})
		}
		links.Pulls[at].Covers = unionText(links.Pulls[at].Covers, in.Covers)
	}
	return links
}

// removeAppLinks takes a whole entry away when only its identity is named, and
// otherwise just the roles or covers named.
func removeAppLinks(links, remove wire.AppLinks) wire.AppLinks {
	for _, in := range remove.Sessions {
		at := slices.IndexFunc(links.Sessions, func(s wire.AppLinkedSession) bool { return s.ID == in.ID })
		switch {
		case at < 0:
		case len(in.Roles) == 0 && len(in.Covers) == 0:
			links.Sessions = slices.Delete(links.Sessions, at, at+1)
		default:
			links.Sessions[at].Roles = withoutText(links.Sessions[at].Roles, in.Roles)
			links.Sessions[at].Covers = withoutText(links.Sessions[at].Covers, in.Covers)
		}
	}
	for _, in := range remove.Actions {
		at := slices.IndexFunc(links.Actions, func(action wire.AppLinkedAction) bool { return action.ID == in.ID })
		switch {
		case at < 0:
		case len(in.Lanes) == 0:
			links.Actions = slices.Delete(links.Actions, at, at+1)
		default:
			links.Actions[at].Lanes = removeLaneCovers(links.Actions[at].Lanes, in.Lanes)
		}
	}
	for _, in := range remove.Pulls {
		at := slices.IndexFunc(links.Pulls, func(p wire.AppLinkedPull) bool { return p.Repo == in.Repo && p.Number == in.Number })
		switch {
		case at < 0:
		case len(in.Covers) == 0:
			links.Pulls = slices.Delete(links.Pulls, at, at+1)
		default:
			links.Pulls[at].Covers = withoutText(links.Pulls[at].Covers, in.Covers)
		}
	}
	return links
}

func removeLaneCovers(have, gone map[string][]string) map[string][]string {
	lanes := maps.Clone(have)
	for lane, covers := range gone {
		if left := withoutText(lanes[lane], covers); len(covers) > 0 && len(left) > 0 {
			lanes[lane] = left
		} else {
			delete(lanes, lane)
		}
	}
	return lanes
}

// httpGetAppLinks reads one key for the same page under the same permission.
func (a *App) httpGetAppLinks(c *gin.Context) {
	actor, install, ok := a.appLinksCaller(c, false)
	if !ok {
		return
	}
	key := c.Query("key")
	err := checkAppLinksChange(wire.AppLinksChange{Key: key})
	var doc appLinksDocument
	if err == nil {
		doc, err = a.loadAppLinks(c.Request.Context(), actor, install.ID)
	}
	if err != nil {
		writeAppError(c, err)
		return
	}
	c.JSON(http.StatusOK, doc.Values[key])
}

// appLinksCaller answers the request itself when the caller may not use the
// links of the application named.
func (a *App) appLinksCaller(c *gin.Context, write bool) (string, addonInstall, bool) {
	actor, ok := a.mcpWebActor(c, write)
	if !ok {
		return "", addonInstall{}, false
	}
	ctx := c.Request.Context()
	install, _, manifest, err := a.appInstallFor(ctx, actor, c.Param("installId"))
	if err == nil && manifest.App == nil {
		err = addonProblem{Code: wire.AppErrNotFound}
	}
	if err == nil {
		err = a.appLinksPermitted(ctx, actor, install.ID)
	}
	if err != nil {
		writeAppError(c, err)
		return "", addonInstall{}, false
	}
	return actor, install, true
}

// httpPutAppLinks is how the web page links things: the user's own browser
// only, and only for an application the user lets see something of theirs.
func (a *App) httpPutAppLinks(c *gin.Context) {
	actor, install, ok := a.appLinksCaller(c, true)
	if !ok {
		return
	}
	var change wire.AppLinksChange
	if decodeStrictJSONBody(c, 32<<10, &change) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": "mcp_input_invalid"})
		return
	}
	links, err := a.setAppLinks(c.Request.Context(), actor, install.ID, change)
	if err != nil {
		writeAppError(c, err)
		return
	}
	c.JSON(http.StatusOK, links)
}
