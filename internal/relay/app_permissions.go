package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// What an application may see of the user's own work, it has to ask for in its
// manifest and the user has to allow. Where the application came from plays no
// part.

// Each member's choices for one install are one reserved state row, which
// neither application data nor application view state can reach.
const appGrantsView = "~grants"

const (
	appPermissionAllow = "allowed"
	appPermissionDeny  = "denied"
)

// appPermission is one thing an application can ask to see. Its name and
// description are the core's own, under "app.permission.<id>" in the catalog.
type appPermission struct {
	id    string
	tools []string
}

// appPermissionTable holds read-only tools only: nothing that changes a plugin
// or a permission may ever be asked for.
var appPermissionTable = []appPermission{
	{id: "conversations", tools: []string{"kite_get_linked_work", sessiontools.ReadConversation}},
	{id: "action_files", tools: []string{sessiontools.ListActionFiles}},
}

// appToolPermission returns the permission that opens a tool.
func appToolPermission(tool string) (string, bool) {
	for _, permission := range appPermissionTable {
		if slices.Contains(permission.tools, tool) {
			return permission.id, true
		}
	}
	return "", false
}

type appGrant struct {
	State string `json:"state"`
	At    int64  `json:"at"`
}

func parseAppGrants(body []byte) (map[string]appGrant, error) {
	grants := map[string]appGrant{}
	if body == nil {
		return grants, nil
	}
	err := json.Unmarshal(body, &grants)
	return grants, err
}

// appGrants reads a member's choices; no entry means not decided yet.
func (a *App) appGrants(ctx context.Context, member, installID string) (map[string]appGrant, error) {
	body, err := a.addons.getAppState(ctx, member, installID, appGrantsView)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return parseAppGrants(body)
}

// appPermissionAllowed reports whether the installed application asks for the
// permission and this member has allowed it. It reads every time: a choice
// taken back counts from the next call.
func (a *App) appPermissionAllowed(ctx context.Context, member, installID, permission string) (bool, error) {
	install, err := a.addons.getInstall(ctx, installID)
	if err != nil {
		return false, err
	}
	manifest, err := install.manifest()
	if err != nil {
		return false, err
	}
	if manifest.App == nil || !slices.Contains(manifest.App.Permissions, permission) {
		return false, nil
	}
	grants, err := a.appGrants(ctx, member, installID)
	return err == nil && grants[permission].State == appPermissionAllow, err
}
