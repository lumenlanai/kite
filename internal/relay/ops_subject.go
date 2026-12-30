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
	"github.com/lumenlanai/kite/kit/redact"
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
// card that already asks keeps the words it was opened with. The only error is a
// connection that ended while reading: nobody could carry that card out.
func (a *App) opsCardLines(ctx context.Context, call opsCall, service mcpService, manifest *addon.Manifest,
	tool mcpCatalogTool, args json.RawMessage, active opsCredentialExecution, old opsStoredPreview) ([]wire.LocalText, error) {
	if old.PreviewHash != "" {
		return append([]wire.LocalText{}, old.Lines...), nil
	}
	var arguments map[string]any
	decoder := json.NewDecoder(bytes.NewReader(args))
	decoder.UseNumber()
	_ = decoder.Decode(&arguments)
	definition := manifest.Tools[tool.Name]
	var lines []wire.LocalText
	// The words read, whole: only to tell which argument repeats them.
	var about string
	if definition.Subject != nil {
		text, err := a.readOpsSubject(ctx, call, service, manifest, definition, arguments, active)
		if code := opsFailureCode(err); code == "mcp_binding_expired" || code == "mcp_credential_gone" || code == "credential_rejected" {
			return nil, err
		}
		if shown := opsCardText(text, active.credential, opsSubjectRunes); shown != "" {
			lines, about = append(lines, opsPolicyText("ops.card.subject", agenttext.P{"text": shown})), text
		}
	}
	schema := definition.InputSchema
	if schema == nil {
		schema = tool.InputSchema
	}
	lines = append(lines, opsArgumentLines(schema, definition.ArgumentNames, arguments, about, active.credential)...)
	if len(lines) == 0 {
		var input opsInputSchema
		_ = json.Unmarshal(schema, &input)
		if definition.Subject == nil && len(input.Properties) == 0 && len(arguments) == 0 {
			lines = []wire.LocalText{opsPolicyText("ops.card.no_inputs", nil)}
		} else {
			lines = []wire.LocalText{opsPolicyText("ops.card.unknown", nil)}
		}
	}
	return lines, nil
}

// opsCardText is one line of a card. Anything shaped like a key, then this
// connection's own credential, is hidden before it is cut.
func opsCardText(text string, credential mcpCredential, limit int) string {
	text, _ = redactCredential(redact.String(text), credential).(string)
	return mcpTrimRunes(strings.Join(strings.Fields(text), " "), limit)
}

// readOpsSubject asks the plugin's read tool for the words; empty when there are
// none. The error says why the tool could not be read.
func (a *App) readOpsSubject(ctx context.Context, call opsCall, service mcpService, manifest *addon.Manifest,
	definition addon.Tool, arguments map[string]any, active opsCredentialExecution) (string, error) {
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
		return "", nil
	}
	raw, err := json.Marshal(passed)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, addonTimeLimitKey{}, opsSubjectSeconds), opsSubjectTimeout)
	defer cancel()
	read := mcpCatalogTool{Name: definition.Subject.Tool, Risk: "read", ReadOnly: true}
	body, err := a.executeAddonTool(ctx, call, service, read, raw, false, active.credential, active.binding, nil)
	if err != nil {
		return "", err
	}
	var envelope struct {
		Content any  `json:"structuredContent"`
		IsError bool `json:"isError"`
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if decoder.Decode(&envelope) != nil || envelope.IsError {
		return "", nil
	}
	return opsSubjectAt(envelope.Content, *definition.Subject, arguments), nil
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
// manifest gives them in each language, else the input definition's. One that
// only repeats about, the whole text the card's subject was cut from, is left out.
func opsArgumentLines(schema json.RawMessage, names map[string]addon.LocalText, arguments map[string]any,
	about string, credential mcpCredential) []wire.LocalText {
	var input opsInputSchema
	_ = json.Unmarshal(schema, &input)
	var lines []wire.LocalText
	for _, name := range slices.Sorted(maps.Keys(arguments)) {
		if addon.SecretKeyName(name) || slices.ContainsFunc(opsIdentifierSuffixes, func(suffix string) bool { return strings.HasSuffix(name, suffix) }) {
			continue
		}
		property := input.Properties[name]
		label := property.Title
		if label == "" {
			label = opsFirstSentence(property.Description)
		}
		zh, en := label, label
		if named, ok := names[name]; ok {
			zh, en = named.ZH, named.EN
		}
		zh, en = opsCardText(zh, credential, opsCardValueRunes), opsCardText(en, credential, opsCardValueRunes)
		raw, _ := opsScalar(arguments[name])
		value := opsCardText(raw, credential, opsCardValueRunes)
		if zh == "" || en == "" || value == "" || slices.Equal(strings.Fields(raw), strings.Fields(about)) {
			continue
		}
		lines = append(lines, wire.LocalText{
			ZH: agenttext.T(agenttext.ZH, "ops.card.field", agenttext.P{"label": zh, "value": value}),
			EN: agenttext.T(agenttext.EN, "ops.card.field", agenttext.P{"label": en, "value": value}),
		})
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
