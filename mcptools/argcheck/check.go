// Package argcheck normalizes and checks MCP arguments using their declared schema.
// It has no dependency on either transport or on the sessiontools registry.
package argcheck

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lumenlanai/kite/kit/agenttext"
)

type Tool struct {
	Name        string
	InputSchema map[string]any
}
type CallerFacts struct {
	SessionID   string
	Transport   bool
	ResolveKey  func(tool, contentHash string) (Idempotency, error)
	Idempotency *Idempotency
}
type Note = string

type Problem struct {
	Path       string `json:"path"`
	Issue      string `json:"issue"`
	Expected   any    `json:"expected,omitempty"`
	Got        any    `json:"got,omitempty"`
	Allowed    any    `json:"allowed,omitempty"`
	Min        any    `json:"min,omitempty"`
	Max        any    `json:"max,omitempty"`
	Length     any    `json:"length,omitempty"`
	DidYouMean string `json:"didYouMean,omitempty"`
	With       string `json:"with,omitempty"`
}

type ArgError struct {
	ExampleTool string    `json:"exampleTool,omitempty"`
	Code        string    `json:"error"`
	Tool        string    `json:"tool"`
	Problems    []Problem `json:"problems"`
	Example     any       `json:"example"`
	Remaining   int       `json:"remaining,omitempty"`
	Reason      string    `json:"reason,omitempty"`
	Guidance    string    `json:"guidance,omitempty"`
}

func (e *ArgError) Error() string { return e.Code }
func (e *ArgError) Message() string {
	if e.Code != "invalid_arguments" {
		var parts []string
		for _, part := range []string{e.Reason, e.Guidance} {
			if part != "" {
				parts = append(parts, part)
			}
		}
		if e.Example != nil {
			example, _ := json.Marshal(e.Example)
			parts = append(parts, string(example))
		}
		return e.Code + "：" + strings.Join(parts, " ")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "invalid_arguments：%s 的参数有 %d 处不对：", e.Tool, len(e.Problems)+e.Remaining)
	for i, p := range e.Problems {
		fmt.Fprintf(&b, "%d. %s (%s)", i+1, p.Path, p.Issue)
		if p.Expected != nil {
			fmt.Fprintf(&b, "，需要 %v", p.Expected)
		}
		if p.Got != nil {
			b.WriteString(agenttext.T(agenttext.ZH, "argcheck.got_type", agenttext.P{"type": argumentType(p.Got)}))
		}
		if p.Allowed != nil {
			fmt.Fprintf(&b, "，可选 %v", p.Allowed)
		}
		if p.Min != nil {
			fmt.Fprintf(&b, "，下限 %v", p.Min)
		}
		if p.Max != nil {
			fmt.Fprintf(&b, "，上限 %v", p.Max)
		}
		if p.DidYouMean != "" {
			fmt.Fprintf(&b, "，你可能想写 %s", p.DidYouMean)
		}
		b.WriteString("；")
	}
	if e.Remaining > 0 {
		fmt.Fprintf(&b, "还有 %d 处；", e.Remaining)
	}
	example, _ := json.Marshal(e.Example)
	fmt.Fprintf(&b, "最小正确示例：%s", example)
	if e.Guidance != "" {
		b.WriteString("；" + e.Guidance)
	}
	return b.String()
}
func NewError(tool Tool, problems ...Problem) *ArgError {
	return newError(tool, nil, problems...)
}

func newError(tool Tool, args map[string]any, problems ...Problem) *ArgError {
	e := &ArgError{Code: "invalid_arguments", Tool: tool.Name, Problems: problems, Example: Example(tool)}
	e.Guidance, _ = tool.InputSchema["x-guidance"].(string)
	applyToolExample(e, args)
	if token, ok := args["confirmationToken"].(string); ok && token != "" {
		for _, problem := range problems {
			if problem.Issue == "one_of" {
				e.Example = map[string]any{"confirmationToken": token}
				e.Guidance = agenttext.T(agenttext.ZH, "argcheck.confirmation_only", nil) + e.Guidance
				break
			}
		}
	}
	if len(e.Problems) > 8 {
		e.Remaining = len(e.Problems) - 8
		e.Problems = e.Problems[:8]
	}
	return e
}

func decode(raw []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	if d.Decode(new(any)) != io.EOF {
		return nil, fmt.Errorf("multiple JSON values")
	}
	return v, nil
}
func Check(tool Tool, caller CallerFacts, raw json.RawMessage) (json.RawMessage, []Note, *ArgError) {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	v, err := decode(raw)
	if err != nil {
		return nil, nil, NewError(tool, Problem{Path: "$", Issue: "type", Expected: "object"})
	}
	var notes []Note
	if encoded, ok := v.(string); ok {
		if parsed, err := decode([]byte(encoded)); err == nil {
			if object, ok := parsed.(map[string]any); ok {
				v = object
				notes = append(notes, "$: "+agenttext.T(agenttext.ZH, "argcheck.object_string", nil))
			}
		}
	}
	args, ok := v.(map[string]any)
	if !ok {
		return nil, nil, NewError(tool, Problem{Path: "$", Issue: "type", Expected: "object", Got: v})
	}
	var problems []Problem
	inputSchema := tool.InputSchema
	if caller.Transport {
		if extra := schema(inputSchema["x-transportProperties"]); len(extra) > 0 {
			inputSchema = copyMap(inputSchema)
			props := copyMap(schema(inputSchema["properties"]))
			for key, value := range extra {
				props[key] = value
			}
			inputSchema["properties"] = props
		}
	}
	v = normalize(inputSchema, v, "", caller, &notes, &problems)
	obj := v.(map[string]any)
	// 确认票默认独占幂等：确认只带票。声明了 x-confirmRepeatsPreview 的工具（服务端摘要含幂等键）确认时原样重复预览参数。
	if ticket, ok := obj["confirmationToken"].(string); ok && ticket != "" && inputSchema["x-confirmRepeatsPreview"] != true {
		if _, present := obj["idempotencyKey"]; present {
			return nil, notes, NewError(tool, Problem{Path: "idempotencyKey", Issue: "not_allowed", Expected: "确认只带确认票"})
		}
	}
	_, acceptsKey := schema(inputSchema["properties"])["idempotencyKey"]
	blankKey := false
	// Only declared keys are normalized. Unsupported keys must still report unknown.
	if key, ok := obj["idempotencyKey"].(string); ok && acceptsKey && strings.TrimSpace(key) == "" {
		delete(obj, "idempotencyKey")
		blankKey = true
	}
	_, hasKey := obj["idempotencyKey"]
	ticket, _ := obj["confirmationToken"].(string)
	explicit := inputSchema["x-idempotency"] == "explicit" || ticket != ""
	derive := acceptsKey && !hasKey && !explicit && caller.ResolveKey != nil
	if derive {
		obj["idempotencyKey"] = "auto-00000000-0000-0000-0000-000000000000"
	}
	validate(inputSchema, v, "", &problems)
	if explicit && blankKey {
		missing := false
		for _, p := range problems {
			if p.Path == "idempotencyKey" && p.Issue == "missing" {
				missing = true
			}
		}
		if !missing {
			problems = append(problems, Problem{Path: "idempotencyKey", Issue: "missing", Expected: "non-blank explicit key"})
		}
	}
	if derive {
		delete(obj, "idempotencyKey")
	}
	if len(problems) == 0 && derive {
		hash, hashErr := ContentHash(obj)
		if hashErr != nil {
			return nil, notes, &ArgError{Code: "derived_key_unavailable", Tool: tool.Name, Reason: "content fingerprint unavailable"}
		}
		idem, keyErr := caller.ResolveKey(tool.Name, hash)
		if keyErr != nil {
			return nil, notes, &ArgError{Code: "derived_key_unavailable", Tool: tool.Name, Reason: "idempotency registry unavailable; retry the same request"}
		}
		// A hybrid tool may decline derivation after checking authenticated
		// branch facts (e.g. a non-action start preview has no key consumer).
		if idem.Key != "" {
			obj["idempotencyKey"] = idem.Key
		}
		if caller.Idempotency != nil {
			*caller.Idempotency = idem
		}
		if idem.Key != "" {
			notes = append(notes, "idempotencyKey: derived (same caller, tool and content within 10 minutes is one retry; change the content or supply a new key for another operation)")
		}
	} else if len(problems) == 0 && hasKey && caller.Idempotency != nil {
		key, _ := obj["idempotencyKey"].(string)
		*caller.Idempotency = Idempotency{Key: key}
	}
	if explicit && !hasKey {
		for _, p := range problems {
			if p.Path == "idempotencyKey" && p.Issue == "missing" {
				e := NewError(tool, problems...)
				e.Code = "idempotency_key_required"
				e.Reason, _ = inputSchema["x-idempotencyReason"].(string)
				if e.Reason == "" {
					e.Reason = "This charged, irreversible or ticket-confirmed operation requires an explicit key; retry with that same key."
				}
				return nil, notes, e
			}
		}
	}
	normalized, _ := json.Marshal(v)
	if len(problems) > 0 {
		return normalized, notes, newError(tool, args, problems...)
	}
	return normalized, notes, nil
}
func Fold(s string) string { return strings.ToLower(strings.ReplaceAll(s, "_", "")) }
func names(s map[string]any) []string {
	out := make([]string, 0, len(s))
	for k := range s {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
func list(v any) []any {
	switch v := v.(type) {
	case []any:
		return v
	case []string:
		out := make([]any, len(v))
		for i, s := range v {
			out[i] = s
		}
		return out
	}
	return nil
}
func schema(v any) map[string]any { s, _ := v.(map[string]any); return s }
func pathAt(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}
func same(a, b any) bool {
	aa, _ := json.Marshal(a)
	bb, _ := json.Marshal(b)
	return bytes.Equal(aa, bb)
}
func matches(s map[string]any, key string) string {
	for _, k := range names(s) {
		p := schema(s[k])
		if Fold(k) == Fold(key) {
			return k
		}
		for _, alias := range list(p["x-aliases"]) {
			if Fold(fmt.Sprint(alias)) == Fold(key) {
				return k
			}
		}
	}
	return ""
}
func copyMap(s map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range s {
		out[k] = v
	}
	return out
}
func argumentType(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case bool:
		return "boolean"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	default:
		return "number"
	}
}
func normalizationNote(path string, before, after any) string {
	beforeType, afterType := argumentType(before), argumentType(after)
	if beforeType != "object" && beforeType != "array" && afterType != "object" && afterType != "array" {
		previous, _ := json.Marshal(before)
		next, _ := json.Marshal(after)
		if len(previous)+len(next) <= 160 {
			return fmt.Sprintf("%s: %s → %s", path, previous, next)
		}
	}
	return path + ": " + beforeType + " → " + afterType
}

func normalize(s map[string]any, v any, path string, caller CallerFacts, notes *[]Note, problems *[]Problem) any {
	original := v
	typ, _ := s["type"].(string)
	if text, ok := v.(string); ok {
		switch typ {
		case "integer", "number":
			if n, err := decode([]byte(text)); err == nil {
				if _, ok := n.(json.Number); ok {
					v = n
				}
			}
		case "boolean":
			if text == "true" || text == "false" {
				v = text == "true"
			}
		case "object", "array":
			if parsed, err := decode([]byte(text)); err == nil {
				if typ == "object" {
					if _, ok := parsed.(map[string]any); ok {
						v = parsed
					}
				} else if _, ok := parsed.([]any); ok {
					v = parsed
				}
			}
		}
	}
	if typ == "integer" {
		if canonical, ok := integer(v); ok {
			v = canonical
		}
	}
	if typ == "array" {
		if _, ok := v.([]any); !ok && v != nil {
			it := schema(s["items"])
			if t := it["type"]; t == "string" || t == "integer" || t == "number" || t == "boolean" {
				switch v.(type) {
				case string, json.Number, bool:
					v = []any{v}
				}
			}
		}
	}
	if aliases := schema(s["x-valueAliases"]); aliases != nil {
		if text, ok := v.(string); ok {
			if mapped, found := aliases[text]; found {
				v = mapped
			}
		}
	}
	switch original.(type) {
	case map[string]any, []any: // Containers have not been traversed or wrapped yet.
	default:
		if !same(original, v) {
			*notes = append(*notes, normalizationNote(path, original, v))
		}
	}
	if obj, ok := v.(map[string]any); ok {
		props := schema(s["properties"])
		out := map[string]any{}
		// Fold names and explicit aliases before deciding whether a single item is present.
		for _, key := range names(obj) {
			target := matches(props, key)
			if target == "" {
				target = key
			}
			ps := schema(props[target])
			if ps == nil {
				ps = schema(s["additionalProperties"])
			}
			value := obj[key]
			if ps != nil {
				value = normalize(ps, value, pathAt(path, target), caller, notes, problems)
			}
			if prev, exists := out[target]; exists && !same(prev, value) {
				*problems = append(*problems, Problem{Path: pathAt(path, target), Issue: "alias_conflict", Got: []any{prev, value}})
			} else {
				out[target] = value
			}
			if key != target {
				*notes = append(*notes, pathAt(path, key)+" → "+pathAt(path, target))
			}
		}
		if single := schema(s["x-singleItem"]); single != nil {
			into, _ := single["into"].(string)
			itemSchema := schema(schema(props[into])["items"])
			itemProps := schema(itemSchema["properties"])
			item := map[string]any{}
			for _, key := range names(out) {
				if _, root := props[key]; root {
					continue
				}
				if matches(itemProps, key) != "" {
					item[key] = out[key]
					delete(out, key)
				}
			}
			if len(item) > 0 {
				if _, exists := out[into]; exists {
					*problems = append(*problems, Problem{Path: pathAt(path, into), Issue: "alias_conflict"})
				} else {
					out[into] = []any{normalize(itemSchema, item, pathAt(path, into)+"[0]", caller, notes, problems)}
					*notes = append(*notes, pathAt(path, into)+": wrapped single item")
				}
			}
		}
		// A confirmation ticket executes the saved arguments, so preview defaults do not apply.
		ticket, confirm := out["confirmationToken"].(string)
		if !confirm || ticket == "" {
			for _, key := range names(props) {
				if _, ok := out[key]; ok {
					continue
				}
				p := schema(props[key])
				if def, ok := p["default"]; ok {
					out[key] = clone(def)
					*notes = append(*notes, pathAt(path, key)+": default")
				} else if p["x-defaultFrom"] == "caller_session" && caller.SessionID != "" {
					out[key] = map[string]any{"kind": "session", "ref": caller.SessionID}
					*notes = append(*notes, pathAt(path, key)+": caller_session")
				}
			}
		}
		return out
	}
	if arr, ok := v.([]any); ok {
		for i, item := range arr {
			arr[i] = normalize(schema(s["items"]), item, fmt.Sprintf("%s[%d]", path, i), caller, notes, problems)
		}
		return arr
	}
	return v
}
func clone(v any) any { b, _ := json.Marshal(v); out, _ := decode(b); return out }
func number(v any) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, e := n.Float64()
		return f, e == nil
	case float64:
		return n, true
	case int:
		return float64(n), true
	case uint64:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}

// integer canonicalizes decimal/exponent notation without constructing powers
// of ten. Its work and allocation are bounded by the supplied token length.
func integer(v any) (json.Number, bool) {
	var token string
	switch n := v.(type) {
	case json.Number:
		token = n.String()
	case int:
		token = strconv.Itoa(n)
	case int64:
		token = strconv.FormatInt(n, 10)
	case uint64:
		token = strconv.FormatUint(n, 10)
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return "", false
		}
		token = strconv.FormatFloat(n, 'g', -1, 64)
	default:
		return "", false
	}
	negative := strings.HasPrefix(token, "-")
	if negative {
		token = strings.TrimPrefix(token, "-")
	}
	mantissa, exponentText := token, ""
	if at := strings.IndexAny(token, "eE"); at >= 0 {
		mantissa, exponentText = token[:at], token[at+1:]
	}
	fraction := 0
	if at := strings.IndexByte(mantissa, '.'); at >= 0 {
		fraction = len(mantissa) - at - 1
		mantissa = mantissa[:at] + mantissa[at+1:]
	}
	digits := strings.TrimLeft(mantissa, "0")
	if digits == "" {
		return "0", true
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return "", false
		}
	}
	var exponent int64
	if exponentText != "" {
		parsed, err := strconv.ParseInt(exponentText, 10, 32)
		if err != nil {
			return "", false
		}
		exponent = parsed
	}
	shift := exponent - int64(fraction)
	if shift >= 0 {
		if int64(len(digits))+shift > 20 {
			return "", false
		}
		digits += strings.Repeat("0", int(shift))
	} else {
		if -shift >= int64(len(digits)) {
			return "", false
		}
		split := int64(len(digits)) + shift
		if strings.Trim(digits[split:], "0") != "" {
			return "", false
		}
		digits = digits[:split]
	}
	if len(digits) > 20 {
		return "", false
	}
	if negative {
		digits = "-" + digits
		if _, err := strconv.ParseInt(digits, 10, 64); err != nil {
			return "", false
		}
	} else if _, err := strconv.ParseUint(digits, 10, 64); err != nil {
		return "", false
	}
	return json.Number(digits), true
}

func validate(s map[string]any, v any, path string, problems *[]Problem) {
	if path == "" {
		path = "$"
	}
	add := func(p Problem) {
		if p.Path == "" {
			p.Path = path
		}
		*problems = append(*problems, p)
	}
	typ, _ := s["type"].(string)
	valid := true
	switch typ {
	case "object":
		_, valid = v.(map[string]any)
	case "array":
		_, valid = v.([]any)
	case "string":
		_, valid = v.(string)
	case "boolean":
		_, valid = v.(bool)
	case "integer":
		_, valid = integer(v)
	case "number":
		_, valid = number(v)
	case "null":
		valid = v == nil
	}
	if !valid {
		add(Problem{Issue: "type", Expected: typ, Got: v})
		return
	}
	if enum := list(s["enum"]); len(enum) > 0 {
		found := false
		for _, allowed := range enum {
			if same(allowed, v) {
				found = true
			}
		}
		if !found {
			add(Problem{Issue: "enum", Got: v, Allowed: enum})
		}
	}
	if c, ok := s["const"]; ok && !same(c, v) {
		add(Problem{Issue: "enum", Got: v, Allowed: []any{c}})
	}
	if obj, ok := v.(map[string]any); ok {
		props := schema(s["properties"])
		for _, r := range list(s["required"]) {
			key := fmt.Sprint(r)
			if _, ok := obj[key]; !ok {
				p := key
				if path != "$" {
					p = pathAt(path, key)
				}
				add(Problem{Path: p, Issue: "missing"})
			}
		}
		for _, key := range names(obj) {
			p := key
			if path != "$" {
				p = pathAt(path, key)
			}
			if ps, ok := props[key]; ok {
				validate(schema(ps), obj[key], p, problems)
			} else if s["additionalProperties"] == false {
				add(Problem{Path: p, Issue: "unknown", DidYouMean: suggestion(props, key)})
			} else if ps := schema(s["additionalProperties"]); ps != nil {
				validate(ps, obj[key], p, problems)
			}
		}
		if alternatives := list(s["x-oneOf"]); len(alternatives) > 0 {
			count := 0
			for _, a := range alternatives {
				present := true
				for _, key := range list(a) {
					val, exists := obj[fmt.Sprint(key)]
					if !exists || val == "" {
						present = false
					}
				}
				if present {
					count++
				}
			}
			if count != 1 {
				add(Problem{Issue: "one_of", Allowed: alternatives})
			}
		}
	}
	if str, ok := v.(string); ok {
		if s["x-trimLength"] == true {
			str = strings.TrimSpace(str)
		}
		length := utf8.RuneCountInString(str)
		if min, ok := number(s["minLength"]); ok && float64(length) < min {
			add(Problem{Issue: "too_short", Min: min, Length: length})
		}
		if max, ok := number(s["maxLength"]); ok && float64(length) > max {
			add(Problem{Issue: "too_long", Max: max, Length: length})
		}
		if pattern, ok := s["pattern"].(string); ok {
			re, err := regexp.Compile(pattern)
			if err == nil && !re.MatchString(str) {
				add(Problem{Issue: "pattern", Expected: pattern})
			}
		}
	}
	if arr, ok := v.([]any); ok {
		if min, ok := number(s["minItems"]); ok && float64(len(arr)) < min {
			add(Problem{Issue: "too_few", Min: min, Length: len(arr)})
		}
		if max, ok := number(s["maxItems"]); ok && float64(len(arr)) > max {
			add(Problem{Issue: "too_many", Max: max, Length: len(arr)})
		}
		for i, item := range arr {
			validate(schema(s["items"]), item, fmt.Sprintf("%s[%d]", path, i), problems)
		}
	}
	if n, ok := number(v); ok {
		if min, ok := number(s["minimum"]); ok && n < min {
			add(Problem{Issue: "out_of_range", Min: min, Got: v})
		}
		if max, ok := number(s["maximum"]); ok && n > max {
			add(Problem{Issue: "out_of_range", Max: max, Got: v})
		}
	}
	if excluded := schema(s["not"]); excluded != nil {
		var ps []Problem
		validate(excluded, v, path, &ps)
		if len(ps) == 0 {
			add(Problem{Issue: "one_of", Expected: "not"})
		}
	}
	// Standard alternatives are validated after normalization; their fields remain in the same object.
	for _, key := range []string{"oneOf", "anyOf", "allOf"} {
		alts := list(s[key])
		if len(alts) == 0 {
			continue
		}
		count := 0
		for _, alt := range alts {
			var ps []Problem
			validate(schema(alt), v, path, &ps)
			if len(ps) == 0 {
				count++
			}
		}
		if key == "oneOf" && count != 1 || key == "anyOf" && count == 0 || key == "allOf" && count != len(alts) {
			add(Problem{Issue: "one_of", Expected: key})
		}
	}
}
func suggestion(props map[string]any, key string) string {
	best := ""
	score := 3
	a := []rune(Fold(key))
	for _, p := range names(props) {
		b := []rune(Fold(p))
		if len(a)-len(b) >= score || len(b)-len(a) >= score {
			continue
		}
		row := make([]int, len(b)+1)
		for j := range row {
			row[j] = j
		}
		for i, ca := range a {
			prev := row[0]
			row[0] = i + 1
			for j, cb := range b {
				old := row[j+1]
				cost := 0
				if ca != cb {
					cost = 1
				}
				row[j+1] = min(row[j]+1, row[j+1]+1, prev+cost)
				prev = old
			}
		}
		if row[len(b)] < score {
			best = p
			score = row[len(b)]
		}
	}
	return best
}

// PublicSchema strips extension keywords and exposes declared server defaults
// as optional, so MCP clients can actually omit server-supplied arguments.
func PublicSchema(s map[string]any) map[string]any {
	out := strip(s).(map[string]any)
	defaults := list(s["x-serverDefaults"])
	if len(defaults) > 0 {
		required := []any{}
		for _, item := range list(s["required"]) {
			supplied := false
			for _, name := range defaults {
				if name == item {
					supplied = true
					break
				}
			}
			if !supplied {
				required = append(required, item)
			}
		}
		out["required"] = required
	}
	// Expose only explicitly documented aliases. The canonical checker still folds
	// them before validating, including rejecting conflicting duplicate values.
	props := schema(out["properties"])
	for key, value := range schema(s["properties"]) {
		aliases := list(schema(value)["x-publicAliases"])
		if len(aliases) == 0 {
			continue
		}
		alternatives := []any{map[string]any{"required": []string{key}}}
		for _, alias := range aliases {
			name := fmt.Sprint(alias)
			props[name] = strip(value)
			alternatives = append(alternatives, map[string]any{"required": []string{name}})
		}
		required := []any{}
		for _, item := range list(out["required"]) {
			if item == key {
				out["allOf"] = append(list(out["allOf"]), map[string]any{"anyOf": alternatives})
			} else {
				required = append(required, item)
			}
		}
		out["required"] = required
	}
	// 顶层组合关键字（oneOf / anyOf / allOf / not）不发给客户端：有些模型接口对
	// tool input_schema 顶层的这些关键字严格校验，整张工具列表会被整次请求拒收。约束本身不变——
	// 服务端 argcheck 照旧强制（它一直在校验），字段说明里也已写清互斥与「至少给一项」。
	for _, key := range []string{"oneOf", "anyOf", "allOf", "not"} {
		if value, ok := out[key]; ok && value != nil {
			hint := "参数之间的互斥与「至少给一项」由服务端校验，按各字段说明填写即可。"
			if desc, _ := out["description"].(string); desc == "" {
				out["description"] = hint
			} else if !strings.Contains(desc, hint) {
				out["description"] = desc + " " + hint
			}
			delete(out, key)
		}
	}
	return out
}
func strip(v any) any {
	node, ok := v.(map[string]any)
	if !ok {
		return v
	}
	out := make(map[string]any, len(node))
	for key, value := range node {
		if strings.HasPrefix(key, "x-") {
			continue
		}
		switch key {
		case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas":
			children := map[string]any{}
			for name, child := range schema(value) {
				children[name] = strip(child)
			}
			out[key] = children
		case "items", "additionalProperties", "additionalItems", "contains", "propertyNames", "not", "if", "then", "else", "unevaluatedProperties", "unevaluatedItems":
			out[key] = strip(value)
		case "oneOf", "anyOf", "allOf", "prefixItems":
			alternatives := list(value)
			public := make([]any, len(alternatives))
			for i, child := range alternatives {
				public[i] = strip(child)
			}
			out[key] = public
		case "required", "enum":
			// A nil Go slice encodes as JSON null, which is not a valid schema array.
			if value == nil {
				out[key] = []any{}
			} else if values, ok := value.([]string); ok && values == nil {
				out[key] = []string{}
			} else if values, ok := value.([]any); ok && values == nil {
				out[key] = []any{}
			} else {
				out[key] = value
			}
		default:
			out[key] = value // default/const/examples are data, not schemas.
		}
	}
	return out
}

func Example(tool Tool) any {
	if v, ok := tool.InputSchema["x-example"]; ok {
		return clone(v)
	}
	return example(tool.InputSchema)
}
func example(s map[string]any) any {
	if v, ok := s["default"]; ok {
		return clone(v)
	}
	if v, ok := s["const"]; ok {
		return clone(v)
	}
	if es := list(s["enum"]); len(es) > 0 {
		return es[0]
	}
	switch s["type"] {
	case "object":
		out := map[string]any{}
		props := schema(s["properties"])
		for _, key := range list(s["required"]) {
			k := fmt.Sprint(key)
			out[k] = example(schema(props[k]))
		}
		if alts := list(s["x-oneOf"]); len(alts) > 0 {
			for _, key := range list(alts[0]) {
				k := fmt.Sprint(key)
				out[k] = example(schema(props[k]))
			}
		}
		return out
	case "array":
		n, _ := number(s["minItems"])
		out := []any{}
		for i := 0; i < int(n); i++ {
			out = append(out, example(schema(s["items"])))
		}
		return out
	case "boolean":
		return false
	case "integer", "number":
		n, ok := number(s["minimum"])
		if !ok {
			n = 0
		}
		return json.Number(strconv.FormatFloat(n, 'f', -1, 64))
	case "string":
		n, _ := number(s["minLength"])
		text := "…"
		if n > 1 {
			text = strings.Repeat("x", int(n))
		}
		if max, ok := number(s["maxLength"]); ok && max == 0 {
			return ""
		}
		return text
	}
	return nil
}

// ValidateSchema catches ambiguous aliases and invalid single-item declarations at registration.
func ValidateSchema(s map[string]any) error {
	props := schema(s["properties"])
	seen := map[string]string{}
	for _, key := range names(props) {
		p := schema(props[key])
		for _, name := range append([]any{key}, list(p["x-aliases"])...) {
			fold := Fold(fmt.Sprint(name))
			if prev, ok := seen[fold]; ok && prev != key {
				return fmt.Errorf("ambiguous argument %s: %s / %s", fold, prev, key)
			}
			seen[fold] = key
		}
		if err := ValidateSchema(p); err != nil {
			return err
		}
	}
	if single := schema(s["x-singleItem"]); single != nil {
		into, _ := single["into"].(string)
		target := schema(props[into])
		if target["type"] != "array" || schema(target["items"])["type"] != "object" {
			return fmt.Errorf("invalid x-singleItem target %q", into)
		}
	}
	if item := schema(s["items"]); item != nil {
		if err := ValidateSchema(item); err != nil {
			return err
		}
	}
	for _, key := range []string{"oneOf", "anyOf", "allOf"} {
		for _, alt := range list(s[key]) {
			if err := ValidateSchema(schema(alt)); err != nil {
				return err
			}
		}
	}
	return nil
}
