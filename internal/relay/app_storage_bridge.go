package relay

import (
	"context"
	"errors"
	"strings"
)

// appStorageKindAllowed is the closed set of storage item kinds an application
// with action_files_manage may select. Account-wide storage ("custom"),
// archives, trash sweeps and project purges are never reachable through it.
func appStorageKindAllowed(kind string) bool {
	switch kind {
	case "action_file", "action_file_versions", "action_folder":
		return true
	}
	return false
}

func (a *App) appStorageActionOwned(ctx context.Context, owner, actionID string) (bool, error) {
	if a.tasks == nil {
		return false, errors.New("request_unavailable")
	}
	t, found, err := a.tasks.GetTask(ctx, actionID)
	if err != nil {
		return false, err
	}
	return found && t.Owner == owner && t.DeletedAt == nil, nil
}

func (a *App) appStorageItemAllowed(ctx context.Context, owner, kind, actionID string) (bool, error) {
	if !appStorageKindAllowed(kind) || strings.TrimSpace(actionID) == "" {
		return false, nil
	}
	return a.appStorageActionOwned(ctx, owner, actionID)
}

// appStoragePrecheck rejects any whole application storage call before it can
// create a ticket or restore anything.
func (a *App) appStoragePrecheck(ctx context.Context, c agentCredential, name string, in storageArgs) error {
	if c.App == nil {
		return nil
	}
	switch name {
	case "kite_preview_storage_cleanup", "kite_restore_storage_items":
		if name == "kite_preview_storage_cleanup" && strings.TrimSpace(in.SuggestionID) != "" {
			return storageErr("invalid_arguments")
		}
		if len(in.Items) == 0 {
			return storageErr("invalid_arguments")
		}
		checked := map[string]bool{}
		for _, item := range in.Items {
			if !appStorageKindAllowed(item.Kind) || strings.TrimSpace(item.ActionID) == "" {
				return storageErr("invalid_arguments")
			}
		}
		for _, item := range in.Items {
			if checked[item.ActionID] {
				continue
			}
			ok, err := a.appStorageActionOwned(ctx, c.Owner, item.ActionID)
			if err != nil {
				return storageErr("request_unavailable")
			}
			if !ok {
				return storageErr("action_not_found")
			}
			checked[item.ActionID] = true
		}
	case "kite_list_storage_trash":
		if strings.TrimSpace(in.ActionID) == "" {
			return storageErr("invalid_arguments")
		}
		ok, err := a.appStorageActionOwned(ctx, c.Owner, in.ActionID)
		if err != nil {
			return storageErr("request_unavailable")
		}
		if !ok {
			return storageErr("action_not_found")
		}
	}
	return nil
}

// appStorageCleanupAllowed checks an already loaded ticket: every selected and
// frozen item must be one of the three action file kinds with an owned action.
func (a *App) appStorageCleanupAllowed(ctx context.Context, owner string, t storageCleanup) bool {
	if t.Owner != "" && t.Owner != owner {
		return false
	}
	if len(t.Items) == 0 && len(t.Selections) == 0 {
		return false
	}
	check := func(kind, actionID string) bool {
		ok, err := a.appStorageItemAllowed(ctx, owner, kind, actionID)
		return err == nil && ok
	}
	for _, item := range t.Items {
		if !check(item.Kind, item.ActionID) {
			return false
		}
	}
	for _, sel := range t.Selections {
		if !check(sel.Kind, sel.ActionID) {
			return false
		}
	}
	return true
}
