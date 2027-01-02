package relay

// Reading a service's other regions. A plugin says which regions there are; the
// relay keeps the queue, reads one region after another and marks the ones that
// failed. The relay knows no vendor's region ids or names.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

const (
	// opsRegionsTimeout covers the credential, the region list and every region
	// of one batch; it stays under what a session's tool call may take.
	opsRegionsTimeout = 30 * time.Second
	// opsRegionsStartBefore: after this long no further region is started.
	opsRegionsStartBefore = 8 * time.Second
	opsRegionsBatch       = 8
	// One call: the plugin gives up by itself at 12 seconds, before the relay
	// does at 14, so that a computer's host does not end it and count a crash.
	opsRegionCallSeconds = 14
	opsRegionCallTimeout = 18 * time.Second
	opsRegionsMax        = 64
	opsRegionNameRunes   = 40
	opsRegionCursorBytes = 8 << 10
)

// opsRegionScheme is what a resources tool declares when it can be read region
// by region.
type opsRegionScheme struct {
	Default string
	Kinds   []string
}

// opsRegionsOf reads the declaration of a service's resources tool: a default
// region and "region" among the kinds. A default alone is not enough.
func opsRegionsOf(tool mcpCatalogTool) (opsRegionScheme, bool) {
	var schema struct {
		Properties struct {
			Region struct {
				Default string `json:"default"`
			} `json:"region"`
			Kind struct {
				Enum []string `json:"enum"`
			} `json:"kind"`
		} `json:"properties"`
	}
	if json.Unmarshal(tool.InputSchema, &schema) != nil {
		return opsRegionScheme{}, false
	}
	scheme := opsRegionScheme{Default: schema.Properties.Region.Default, Kinds: schema.Properties.Kind.Enum}
	if !opsRegionID(scheme.Default) || !slices.Contains(scheme.Kinds, "region") {
		return opsRegionScheme{}, false
	}
	scheme.Kinds = slices.DeleteFunc(scheme.Kinds, func(kind string) bool { return kind == "region" || kind == "" })
	return scheme, true
}

func (a *App) opsRegionsDeclared(ctx context.Context, serviceID, name string) (opsRegionScheme, bool) {
	tools, err := a.mcp.store.listTools(ctx, serviceID)
	if err != nil {
		return opsRegionScheme{}, false
	}
	i := slices.IndexFunc(tools, func(tool mcpCatalogTool) bool { return tool.Name == name })
	if i < 0 {
		return opsRegionScheme{}, false
	}
	return opsRegionsOf(tools[i])
}

// opsRegionCursor holds only regions not read yet and no page position. "new"
// has not asked for the list; "left" has, and Queue is what remains.
type opsRegionCursor struct {
	State string   `json:"s"`
	Kind  string   `json:"k"`
	Read  string   `json:"read,omitempty"`
	Queue []string `json:"q,omitempty"`
}

func (c opsRegionCursor) encode() string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

// A request that names no kind goes on with the cursor's; kinds are the ones the
// service declares.
func decodeOpsRegionCursor(value, kind string, kinds []string) (opsRegionCursor, bool) {
	var cursor opsRegionCursor
	if len(value) > opsRegionCursorBytes {
		return cursor, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || decodeActionArguments(raw, &cursor) != nil || kind != "" && cursor.Kind != kind ||
		cursor.Kind != "" && !slices.Contains(kinds, cursor.Kind) {
		return cursor, false
	}
	switch cursor.State {
	case "new":
		return cursor, opsRegionID(cursor.Read) && len(cursor.Queue) == 0
	case "left":
		invalid := func(id string) bool { return !opsRegionID(id) }
		return cursor, cursor.Read == "" && len(cursor.Queue) > 0 && len(cursor.Queue) <= opsRegionsMax &&
			!slices.ContainsFunc(cursor.Queue, invalid)
	}
	return cursor, false
}

func opsRegionID(id string) bool {
	return id != "" && len(id) <= 64 && strings.Trim(id, "abcdefghijklmnopqrstuvwxyz0123456789-") == ""
}

// decodeOpsResources reads a plugin's answer. What only the relay may say about
// regions is kept out of view, whatever shape a plugin gave it; the regions the
// plugin named are returned unread.
func decodeOpsResources(raw []byte, view *wire.OpsResources) (json.RawMessage, error) {
	answer := struct {
		*wire.OpsResources
		Regions      json.RawMessage `json:"regions"`
		OtherRegions json.RawMessage `json:"otherRegions"`
		RegionsLeft  json.RawMessage `json:"regionsLeft"`
		KindOptions  json.RawMessage `json:"kindOptions"`
	}{OpsResources: view}
	err := json.Unmarshal(raw, &answer)
	return answer.Regions, err
}

// opsPluginRegions checks the regions a plugin named, as any outside input.
func opsPluginRegions(raw json.RawMessage) ([]wire.OpsRegion, error) {
	var named, regions []wire.OpsRegion
	if len(raw) == 0 || json.Unmarshal(raw, &named) != nil {
		return nil, errMCPBadResponse
	}
	seen := make(map[string]bool, len(named))
	for _, region := range named {
		if !opsRegionID(region.ID) || seen[region.ID] || len(regions) == opsRegionsMax {
			continue
		}
		seen[region.ID] = true
		clean := wire.OpsRegion{ID: region.ID}
		if region.Name != nil && *region.Name != (wire.LocalText{}) {
			clean.Name = &wire.LocalText{
				ZH: mcpTrimRunes(region.Name.ZH, opsRegionNameRunes), EN: mcpTrimRunes(region.Name.EN, opsRegionNameRunes),
			}
		}
		regions = append(regions, clean)
	}
	return regions, nil
}

func opsRegionName(named []wire.OpsRegion, id string) *wire.LocalText {
	if i := slices.IndexFunc(named, func(region wire.OpsRegion) bool { return region.ID == id }); i >= 0 {
		return named[i].Name
	}
	return nil
}

// opsRegionEntry says how reading one region went. It was read in full only if
// the call, the answer's status and every kind's status all say so.
func opsRegionEntry(id string, named []wire.OpsRegion, view wire.OpsResources, err error) wire.OpsRegion {
	entry := wire.OpsRegion{ID: id, Name: opsRegionName(named, id), Status: "ok"}
	if err != nil {
		entry.Status, entry.Code = opsBlockStatus(err), opsFailureCode(err)
		return entry
	}
	entry.Total, entry.Next, entry.Kinds = view.Total, view.Next, view.Kinds
	statuses := []string{view.Status}
	for _, kind := range view.Kinds {
		statuses = append(statuses, kind.Status)
	}
	for _, status := range statuses {
		switch status {
		case "", "ok", "empty", "not_activated":
		case "permission_denied":
			entry.Status = status
			return entry
		default:
			entry.Status = "unreachable"
		}
	}
	return entry
}

// opsUnread is why something that answered was not read, as a record says it.
func opsUnread(status string) error {
	if status == "permission_denied" {
		return addonProblem{Code: "ops_permission_denied"}
	}
	return addonProblem{Code: "mcp_upstream_unreachable"}
}

// opsNothingRead is why reads that got answers still read nothing: no rows, no
// region read in full and no kind read. It is nil when something was read.
func opsNothingRead(rows int, regions ...wire.OpsRegion) error {
	read := func(region wire.OpsRegion) bool {
		return region.Status == "ok" ||
			slices.ContainsFunc(region.Kinds, func(kind wire.OpsKindCount) bool { return kind.Status == "ok" })
	}
	if rows > 0 || len(regions) == 0 || slices.ContainsFunc(regions, read) {
		return nil
	}
	status := "permission_denied"
	for _, region := range regions {
		if region.Status != status {
			status = region.Status
		}
	}
	return opsUnread(status)
}

// decodeOpsAnswer reads the framed result of a resources call.
func decodeOpsAnswer(result json.RawMessage, view *wire.OpsResources) (json.RawMessage, error) {
	var wrapped struct {
		Structured json.RawMessage `json:"structuredContent"`
	}
	if json.Unmarshal(result, &wrapped) != nil {
		return nil, errMCPBadResponse
	}
	named, err := decodeOpsResources(wrapped.Structured, view)
	if err != nil {
		return nil, errMCPBadResponse
	}
	return named, nil
}

// opsRegionAnswer adds to the reading of one region what a regional service
// answers with. first is a read that named no region and no page: it also says
// how to go on to the other regions.
func opsRegionAnswer(view *wire.OpsResources, scheme opsRegionScheme, region, kind string, first bool, named json.RawMessage, err error) {
	// A plugin that names its region badly only loses the name.
	regions, _ := opsPluginRegions(named)
	entry := opsRegionEntry(region, regions, *view, err)
	if err != nil && len(view.Regions) == 1 {
		// Rows kept from an earlier read keep what was known about the region.
		entry = view.Regions[0]
		entry.Status, entry.Code = opsBlockStatus(err), opsFailureCode(err)
	}
	view.Regions, view.KindOptions = []wire.OpsRegion{entry}, scheme.Kinds
	if first {
		view.OtherRegions = opsRegionCursor{State: "new", Kind: kind, Read: region}.encode()
	}
}

// opsRegionFailed reports a failure that is this region's own, so the next one
// is still read. Anything else (the computer is offline, the credential is
// refused, the user has to act, the plugin is off) ends the batch.
func opsRegionFailed(err error) bool {
	var problem addonProblem
	if errors.As(err, &problem) {
		switch problem.Code {
		case "ops_permission_denied", "ops_upstream_rejected", "mcp_input_invalid":
			return true
		}
		return problem.unanswered
	}
	return errors.Is(err, errMCPBadResponse)
}

// readOtherRegions reads regions not read yet, one after another, until one has
// rows, the batch is full or the time to start another has passed. The
// credential is read once and the batch is one record.
func (a *App) readOtherRegions(ctx context.Context, svc mcpService, tool mcpCatalogTool, call opsCall,
	scheme opsRegionScheme, cursor opsRegionCursor) (wire.OpsResources, error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, opsRegionsTimeout)
	defer cancel()
	view := wire.OpsResources{Status: "ok", Rows: []wire.OpsResource{}, KindOptions: scheme.Kinds,
		FetchedAt: start.UTC().Format(time.RFC3339)}
	call.Status = "running"
	if err := insertOpsCall(ctx, a.opsCalls().db, call); err != nil {
		return view, err
	}
	var credential mcpCredential
	var binding mcpBinding
	fail := func(err error) (wire.OpsResources, error) {
		if recordErr := a.recordOpsOutcome(ctx, &call, nil, err, "running"); recordErr != nil {
			return wire.OpsResources{}, recordErr
		}
		return opsResourcesFailure(err)
	}
	ctx = a.opsCredentialContext(withMCPEgressActor(ctx, call.Member, "call"), svc, call.ID)
	credential, binding, err := a.credentialFor(ctx, svc, call.Member, 0)
	if err != nil {
		return fail(err)
	}
	defer credential.Ops.Close()
	read := func(args map[string]string) (wire.OpsResources, json.RawMessage, error) {
		var answer wire.OpsResources
		raw, _ := json.Marshal(args)
		callCtx, done := context.WithTimeout(context.WithValue(ctx, addonTimeLimitKey{}, opsRegionCallSeconds), opsRegionCallTimeout)
		defer done()
		result, err := a.executeOpsWithCredential(callCtx, call, svc, tool, raw, false, credential, binding)
		if err != nil {
			return answer, nil, err
		}
		named, err := decodeOpsAnswer(result, &answer)
		return answer, named, err
	}
	queue, listed := cursor.Queue, []wire.OpsRegion(nil)
	if cursor.State == "new" {
		answer, raw, err := read(map[string]string{"kind": "region"})
		// A list that was not read is not "no other regions", with or without one.
		if err == nil && answer.Status == "ok" {
			listed, err = opsPluginRegions(raw)
		}
		if err == nil && len(listed) == 0 {
			err = opsUnread(answer.Status)
		}
		if err != nil {
			return fail(err)
		}
		for _, region := range listed {
			if region.ID != cursor.Read {
				queue = append(queue, region.ID)
			}
		}
	}
	var stopped, failed error
	// A call always gets somewhere: the list, or at least one region.
	for progressed := cursor.State == "new"; len(queue) > 0 && len(view.Regions) < opsRegionsBatch && len(view.Rows) == 0 &&
		(!progressed || time.Since(start) < opsRegionsStartBefore); progressed = true {
		args := map[string]string{"region": queue[0]}
		if cursor.Kind != "" {
			args["kind"] = cursor.Kind
		}
		answer, raw, err := read(args)
		if err != nil && !opsRegionFailed(err) {
			stopped = err
			break
		}
		named, _ := opsPluginRegions(raw)
		entry := opsRegionEntry(queue[0], append(named, listed...), answer, err)
		view.Regions = append(view.Regions, entry)
		if err != nil {
			failed = err
		} else {
			view.Rows = append(view.Rows, answer.Rows...)
			view.Total += answer.Total
		}
		queue = queue[1:]
	}
	if stopped != nil && len(view.Regions) == 0 {
		return fail(stopped)
	}
	unnamed := func(region wire.OpsRegion) bool { return region.Status != "ok" && region.Name == nil }
	// A failed region has no name of its own. A batch that did not start from the
	// list asks for it once; without an answer the name stays out.
	if stopped == nil && cursor.State != "new" && slices.ContainsFunc(view.Regions, unnamed) {
		if _, raw, err := read(map[string]string{"kind": "region"}); err == nil {
			named, _ := opsPluginRegions(raw)
			for i, region := range view.Regions {
				if unnamed(region) {
					view.Regions[i].Name = opsRegionName(named, region.ID)
				}
			}
		}
	}
	if len(queue) > 0 {
		view.OtherRegions = opsRegionCursor{State: "left", Kind: cursor.Kind, Queue: queue}.encode()
		view.RegionsLeft = len(queue)
	}
	if n := len(view.Regions); n > 0 && len(view.Rows) == 0 &&
		!slices.ContainsFunc(view.Regions, func(region wire.OpsRegion) bool { return region.Status == "ok" }) {
		view.Status = view.Regions[n-1].Status
	}
	if unread := opsNothingRead(len(view.Rows), view.Regions...); unread == nil {
		failed = nil
	} else if failed == nil {
		failed = unread
	}
	record, _ := json.Marshal(map[string]any{"content": []any{}, "structuredContent": view})
	if err := a.recordOpsOutcome(ctx, &call, boundOpsResult(record, false, opsResultMaxBytes), failed, "running"); err != nil {
		return view, err
	}
	return view, nil
}

// opsResourcesFailure answers a read that got nothing.
func opsResourcesFailure(err error) (wire.OpsResources, error) {
	code := opsFailureCode(err)
	if code == "mcp_input_invalid" || code == "invalid_arguments" {
		return wire.OpsResources{}, mcpFailure(code, opsInputField(err))
	}
	return wire.OpsResources{Status: opsBlockStatus(err), Code: code, Rows: []wire.OpsResource{}}, nil
}
