package relay

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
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

// appDataRequest is the arguments of kite_get_app_data and kite_set_app_data.
type appDataRequest struct {
	App             string               `json:"app"`
	Key             string               `json:"key"`
	Value           json.RawMessage      `json:"value"`
	ExpectedVersion *int64               `json:"expectedVersion"`
	Links           *wire.AppLinksChange `json:"links"`
}

// valid says whether the arguments fit: a read takes at most the key of the
// association table to return, a write is either a setting or a change of links.
func (in appDataRequest) valid(read bool) bool {
	setting := in.Key != "" || in.Value != nil || in.ExpectedVersion != nil
	switch {
	case read:
		return in.Value == nil && in.ExpectedVersion == nil && in.Links == nil &&
			(in.Key == "" || strings.HasPrefix(in.Key, appLinksPrefix))
	case in.Links != nil:
		return !setting
	}
	return in.Value != nil && in.ExpectedVersion != nil
}

// appDataTool serves kite_get_app_data and kite_set_app_data.
func (a *App) appDataTool(ctx context.Context, who mcpCaller, method string, raw json.RawMessage) (any, error) {
	var in appDataRequest
	read := method == sessiontools.GetAppData
	if decodeActionArguments(raw, &in) != nil || !in.valid(read) {
		return nil, addonProblem{Code: "mcp_input_invalid"}
	}
	// An application that could write the table would decide for itself what it sees.
	if in.Links != nil && who.app != nil {
		return nil, addonProblem{Code: wire.AppErrDataReserved, Field: "links"}
	}
	install, err := a.appDataInstall(ctx, who, in.App)
	if err != nil {
		return nil, err
	}
	switch {
	case read:
		return a.readAppData(ctx, who, install, in.Key)
	case in.Links != nil:
		if _, err := a.setAppLinks(ctx, who.member, install.ID, *in.Links); err != nil {
			return nil, err
		}
		return a.readAppData(ctx, who, install, in.Links.Key)
	}
	return a.setAppData(ctx, who.member, install, in.Key, in.Value, *in.ExpectedVersion)
}

// readAppData returns the settings and the keys of the association table, with
// one key's content when asked. An application reads the table only while the
// member lets it see sessions.
func (a *App) readAppData(ctx context.Context, who mcpCaller, install addonInstall, key string) (wire.AppData, error) {
	out, err := a.getAppData(ctx, who.member, install)
	if err != nil {
		return out, err
	}
	if who.app != nil {
		allowed, err := a.appPermissionAllowed(ctx, who.member, install.ID, "conversations")
		if err != nil {
			return out, err
		}
		if !allowed {
			if key != "" {
				return wire.AppData{}, addonProblem{Code: wire.AppErrPermissionRequired, Permission: "conversations"}
			}
			return out, nil
		}
	}
	doc, err := a.loadAppLinks(ctx, who.member, install.ID)
	if err != nil {
		return out, err
	}
	out.LinkKeys = slices.Sorted(maps.Keys(doc.Values))
	if key != "" {
		links := doc.Values[key]
		out.Links = &links
	}
	return out, nil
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
	// What is kept is what was checked: a repeated field name must not carry
	// something past the checks. Numbers keep the digits they were written with.
	var decoded any
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.UseNumber()
	if decoder.Decode(&decoded) != nil || requireActionJSONEOF(decoder) != nil {
		return nil, addonProblem{Code: "mcp_input_invalid", Field: "value"}
	}
	stored, err := json.Marshal(decoded)
	if err != nil {
		return nil, addonProblem{Code: "mcp_input_invalid", Field: "value"}
	}
	if len(key)+len(stored) > appDataKeyBytes {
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
	return stored, nil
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
	if _, next, raw, refused := flowToolRefusal(err, false); refused {
		out, _ := json.Marshal(gin.H{"isError": true, "content": []gin.H{{"type": "text", "text": next}}, "structuredContent": raw})
		return out
	}
	var conflict dispatchPolicyConflictViewError
	if errors.As(err, &conflict) {
		detail := gin.H{"code": errPolicyConflict, "error": errPolicyConflict, "message": conflict.hint}
		if conflict.Current != nil {
			detail["current"] = *conflict.Current
		}
		raw, _ := json.Marshal(gin.H{"isError": true, "content": []gin.H{{"type": "text", "text": errPolicyConflict}}, "structuredContent": detail})
		return raw
	}
	var inUse dispatchTierInUseError
	if errors.As(err, &inUse) {
		detail := gin.H{"code": errTierInUse, "error": errTierInUse, "message": inUse.hint, "references": inUse.References}
		raw, _ := json.Marshal(gin.H{"isError": true, "content": []gin.H{{"type": "text", "text": errTierInUse}}, "structuredContent": detail})
		return raw
	}
	var ruleErr *ruleError
	if errors.As(err, &ruleErr) && len(ruleErr.candidates) > 0 {
		detail := gin.H{"code": ruleErr.code, "error": ruleErr.code, "candidates": ruleErr.candidates}
		raw, _ := json.Marshal(gin.H{"isError": true, "content": []gin.H{{"type": "text", "text": ruleErr.code}}, "structuredContent": detail})
		return raw
	}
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

// appPolicyOffResult names the service and the kind of step its settings turned
// off, for the web page to offer changing them.
func (a *App) appPolicyOffResult(denied *wire.MCPServicesDenied, target appToolTarget) json.RawMessage {
	if denied.Code != wire.AppErrOpsNotAllowed {
		return nil
	}
	raw, _ := json.Marshal(gin.H{"isError": true, "content": []gin.H{{"type": "text", "text": denied.Code}},
		"structuredContent": gin.H{"code": denied.Code, "serviceId": target.service.ID,
			"risk": opsRisk(a.opsCurrentToolRisk(target.service, target.tool))}})
	return raw
}
