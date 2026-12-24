package relay

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/redact"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// An application's settings, shared by the application and the member's agents,
// are one reserved state row. View names cannot contain "~".
const (
	appDataView     = "~data"
	appDataKeyBytes = 16 << 10
	appDataMaxBytes = 128 << 10
)

type appDataDocument struct {
	Version int64                      `json:"version"`
	Values  map[string]json.RawMessage `json:"values"`
}

func parseAppData(body []byte) (appDataDocument, error) {
	var doc appDataDocument
	if body != nil {
		if err := json.Unmarshal(body, &doc); err != nil {
			return doc, err
		}
	}
	if doc.Values == nil {
		doc.Values = map[string]json.RawMessage{}
	}
	return doc, nil
}

// appDataTool serves kite_get_app_data and kite_set_app_data.
func (a *App) appDataTool(ctx context.Context, who mcpCaller, method string, raw json.RawMessage) (any, error) {
	var in struct {
		App             string          `json:"app"`
		Key             string          `json:"key"`
		Value           json.RawMessage `json:"value"`
		ExpectedVersion *int64          `json:"expectedVersion"`
	}
	read := method == sessiontools.GetAppData
	if decodeActionArguments(raw, &in) != nil || read && (in.Key != "" || in.Value != nil || in.ExpectedVersion != nil) ||
		!read && (in.Value == nil || in.ExpectedVersion == nil) {
		return nil, addonProblem{Code: "mcp_input_invalid"}
	}
	install, err := a.appDataInstall(ctx, who, in.App)
	if err != nil {
		return nil, err
	}
	if read {
		return a.getAppData(ctx, who.member, install)
	}
	return a.setAppData(ctx, who.member, install, in.Key, in.Value, *in.ExpectedVersion)
}

// appDataInstall picks whose settings are touched: an application only ever
// gets its own, an agent names an installed one.
func (a *App) appDataInstall(ctx context.Context, who mcpCaller, name string) (addonInstall, error) {
	if a.addons.db == nil {
		return addonInstall{}, addonProblem{Code: wire.AppErrStoreDown}
	}
	if who.app != nil {
		if name != "" && name != who.app.name {
			return addonInstall{}, addonProblem{Code: "mcp_input_invalid", Field: "app"}
		}
		return a.addons.getInstall(ctx, who.app.installID)
	}
	if name == "" {
		return addonInstall{}, addonProblem{Code: "mcp_input_invalid", Field: "app"}
	}
	install, _, err := a.findAppByName(ctx, who.member, name)
	return install, err
}

func (a *App) getAppData(ctx context.Context, member string, install addonInstall) (wire.AppData, error) {
	body, err := a.addons.getAppState(ctx, member, install.ID, appDataView)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return wire.AppData{}, err
	}
	doc, err := parseAppData(body)
	return wire.AppData{App: install.Name, Values: doc.Values, Version: doc.Version}, err
}

// setAppData writes one setting if the settings are still at version expected.
// A null value removes the key.
func (a *App) setAppData(ctx context.Context, member string, install addonInstall, key string, value json.RawMessage, expected int64) (wire.AppData, error) {
	stored, err := appDataValue(key, value)
	if err != nil {
		return wire.AppData{}, err
	}
	var doc appDataDocument
	err = a.addons.updateAppState(ctx, member, install.ID, appDataView, time.Now(), func(body []byte) ([]byte, error) {
		var err error
		if doc, err = parseAppData(body); err != nil {
			return nil, err
		}
		if current := doc.Version; current != expected {
			return nil, addonProblem{Code: wire.AppErrDataConflict, CurrentVersion: &current}
		}
		if stored == nil {
			delete(doc.Values, key)
		} else {
			doc.Values[key] = stored
		}
		if values, err := json.Marshal(doc.Values); err != nil {
			return nil, err
		} else if len(values) > appDataMaxBytes {
			return nil, addonProblem{Code: wire.AppErrDataTooLarge}
		}
		doc.Version++
		return json.Marshal(doc)
	})
	if errors.Is(err, sql.ErrNoRows) {
		err = addonProblem{Code: wire.AppErrNotFound}
	}
	if err != nil {
		return wire.AppData{}, err
	}
	a.auditAppDataSet(member, install, key, len(stored))
	return wire.AppData{App: install.Name, Values: doc.Values, Version: doc.Version}, nil
}

// appDataValue checks one write before it reaches the store and returns what to
// keep, nil when the key is to be removed. No error repeats the content.
func appDataValue(key string, value json.RawMessage) (json.RawMessage, error) {
	if key == "" {
		return nil, addonProblem{Code: "mcp_input_invalid", Field: "key"}
	}
	// Associations have their own rules and are never written as plain settings.
	if strings.HasPrefix(key, "links:") {
		return nil, addonProblem{Code: wire.AppErrDataReserved, Field: "key"}
	}
	var decoded any
	var compact bytes.Buffer
	if json.Unmarshal(value, &decoded) != nil || json.Compact(&compact, value) != nil {
		return nil, addonProblem{Code: "mcp_input_invalid", Field: "value"}
	}
	if len(key)+compact.Len() > appDataKeyBytes {
		return nil, addonProblem{Code: wire.AppErrDataTooLarge}
	}
	// The pair catches "name": "value" forms that neither half shows alone.
	pair, err := json.Marshal(map[string]json.RawMessage{key: value})
	if err != nil {
		return nil, addonProblem{Code: "mcp_input_invalid", Field: "value"}
	}
	if appDataSecret(map[string]any{key: decoded}) || appDataSecret(string(pair)) {
		return nil, addonProblem{Code: wire.AppErrSecretContent}
	}
	if decoded == nil {
		return nil, nil
	}
	return compact.Bytes(), nil
}

// appDataSecret reports whether a field name or any text in v is shaped like a
// secret.
func appDataSecret(v any) bool {
	switch value := v.(type) {
	case string:
		_, found := redact.FindSecretForm([]byte(value))
		return found
	case []any:
		return slices.ContainsFunc(value, appDataSecret)
	case map[string]any:
		for name, field := range value {
			if addon.SecretKeyName(name) || appDataSecret(name) || appDataSecret(field) {
				return true
			}
		}
	}
	return false
}

func (a *App) auditAppDataSet(member string, install addonInstall, key string, size int) {
	if a.audit == nil {
		return
	}
	detail, _ := json.Marshal(map[string]any{"app": install.Name, "key": key, "bytes": size})
	a.audit.Log(AuditEntry{At: time.Now().UTC(), Kind: "app.data_set", Actor: member, Target: install.ID, Result: "ok", Detail: string(detail)})
}

// appFailureResult carries to an application what a code alone cannot say: the
// version its settings write lost to, or the permission it lacks.
func appFailureResult(err error) json.RawMessage {
	var problem addonProblem
	if !errors.As(err, &problem) || problem.CurrentVersion == nil && problem.Permission == "" {
		return nil
	}
	detail := gin.H{"code": problem.Code}
	if problem.CurrentVersion != nil {
		detail["currentVersion"] = *problem.CurrentVersion
	}
	if problem.Permission != "" {
		detail["permission"] = problem.Permission
	}
	raw, _ := json.Marshal(gin.H{"isError": true, "content": []gin.H{{"type": "text", "text": problem.Code}},
		"structuredContent": detail})
	return raw
}
