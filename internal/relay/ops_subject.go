package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

const (
	opsSubjectTimeout = 10 * time.Second
	// Leaves room inside the timeout for reaching the plugin's computer.
	opsSubjectSeconds  = 7
	opsSubjectRunes    = 200
	opsCardValueRunes  = 120
	opsCardFieldsLimit = 6
)

// opsIdentifierSuffixes end the names of arguments that mean nothing to people.
var opsIdentifierSuffixes = []string{"id", "Id", "ID", "key", "Key", "token", "version", "Version", "digest", "hash"}

type opsInputSchema struct {
	Properties map[string]struct {
		Title       string `json:"title"`
		Description string `json:"description"`
	} `json:"properties"`
	Required []string `json:"required"`
}

// opsCardLines says on a card what a call without its own preview is about. A
// card that already asks keeps the words it was opened with.
func (a *App) opsCardLines(ctx context.Context, call opsCall, service mcpService, manifest *addon.Manifest,
	tool mcpCatalogTool, args json.RawMessage, active opsCredentialExecution, old opsStoredPreview) []wire.LocalText {
	if old.PreviewHash != "" {
		return append([]wire.LocalText{}, old.Lines...)
	}
	var arguments map[string]any
	decoder := json.NewDecoder(bytes.NewReader(args))
	decoder.UseNumber()
	_ = decoder.Decode(&arguments)
	definition := manifest.Tools[tool.Name]
	if definition.Subject != nil {
		text := a.readOpsSubject(ctx, call, service, manifest, definition, arguments, active)
		if text = opsCardText(text, active.credential, opsSubjectRunes); text != "" {
			return []wire.LocalText{opsPolicyText("ops.card.subject", agenttext.P{"text": text})}
		}
	}
	schema := definition.InputSchema
	if schema == nil {
		schema = tool.InputSchema
	}
	if lines := opsArgumentLines(schema, arguments, active.credential); len(lines) > 0 {
		return lines
	}
	return []wire.LocalText{opsPolicyText("ops.card.unknown", nil)}
}

// opsCardText is one line of a card. Credentials are hidden before it is cut.
func opsCardText(text string, credential mcpCredential, limit int) string {
	text, _ = redactCredential(text, credential).(string)
	return mcpTrimRunes(strings.Join(strings.Fields(text), " "), limit)
}

// readOpsSubject asks the plugin's read tool for the words; empty when it
// cannot be read, which never stops the card.
func (a *App) readOpsSubject(ctx context.Context, call opsCall, service mcpService, manifest *addon.Manifest,
	definition addon.Tool, arguments map[string]any, active opsCredentialExecution) string {
	var own, wanted opsInputSchema
	_ = json.Unmarshal(definition.InputSchema, &own)
	_ = json.Unmarshal(manifest.Tools[definition.Subject.Tool].InputSchema, &wanted)
	passed := make(map[string]any)
	for name := range wanted.Properties {
		if _, shared := own.Properties[name]; shared {
			if value, given := arguments[name]; given {
				passed[name] = value
			}
		}
	}
	if slices.ContainsFunc(wanted.Required, func(name string) bool { _, given := passed[name]; return !given }) {
		return ""
	}
	raw, err := json.Marshal(passed)
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, addonTimeLimitKey{}, opsSubjectSeconds), opsSubjectTimeout)
	defer cancel()
	read := mcpCatalogTool{Name: definition.Subject.Tool, Risk: "read", ReadOnly: true}
	body, err := a.executeAddonTool(ctx, call, service, read, raw, false, active.credential, active.binding, nil)
	if err != nil {
		return ""
	}
	var envelope struct {
		Content any  `json:"structuredContent"`
		IsError bool `json:"isError"`
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if decoder.Decode(&envelope) != nil || envelope.IsError {
		return ""
	}
	return opsSubjectAt(envelope.Content, *definition.Subject, arguments)
}

// opsSubjectAt follows the subject's path through a read tool's result.
func opsSubjectAt(value any, subject addon.Subject, arguments map[string]any) string {
	steps, ok := subject.Steps()
	if !ok {
		return ""
	}
	for _, step := range steps {
		object, _ := value.(map[string]any)
		value = object[step.Field]
		if step.Key == "" {
			continue
		}
		want, ok := opsScalar(arguments[step.Argument])
		if !ok {
			return ""
		}
		list, _ := value.([]any)
		i := slices.IndexFunc(list, func(item any) bool {
			element, _ := item.(map[string]any)
			got, ok := opsScalar(element[step.Key])
			return ok && got == want
		})
		if i < 0 {
			return ""
		}
		value = list[i]
	}
	text, _ := value.(string)
	return text
}

func opsScalar(value any) (string, bool) {
	switch v := value.(type) {
	case string:
		return v, true
	case json.Number:
		return v.String(), true
	}
	return "", false
}

// opsArgumentLines lists the arguments people can read, under the names the
// input definition gives them.
func opsArgumentLines(schema json.RawMessage, arguments map[string]any, credential mcpCredential) []wire.LocalText {
	var input opsInputSchema
	_ = json.Unmarshal(schema, &input)
	var lines []wire.LocalText
	for _, name := range slices.Sorted(maps.Keys(arguments)) {
		if slices.ContainsFunc(opsIdentifierSuffixes, func(suffix string) bool { return strings.HasSuffix(name, suffix) }) {
			continue
		}
		property := input.Properties[name]
		label := property.Title
		if label == "" {
			label = opsFirstSentence(property.Description)
		}
		label = opsCardText(label, credential, opsCardValueRunes)
		value, _ := opsScalar(arguments[name])
		value = opsCardText(value, credential, opsCardValueRunes)
		if label == "" || value == "" {
			continue
		}
		lines = append(lines, opsPolicyText("ops.card.field", agenttext.P{"label": label, "value": value}))
		if len(lines) == opsCardFieldsLimit {
			break
		}
	}
	return lines
}

func opsFirstSentence(text string) string {
	for _, end := range []string{"\n", "。", "！", "？", ". ", "! ", "? "} {
		text, _, _ = strings.Cut(text, end)
	}
	return strings.TrimSuffix(strings.TrimSpace(text), ".")
}
