package redact

import (
	"bytes"
	"encoding/json"
	"regexp"
)

var sensitiveJSONKey = regexp.MustCompile(`(?i)(password|passwd|secret|token|api[-_]?key|secret_?access_?key)$`)

// JSONLines redacts string values in each JSON line without changing its structure.
// Malformed lines retain the historical plain-text redaction fallback.
func JSONLines(data []byte) []byte {
	lines := bytes.Split(data, []byte("\n"))
	for i, line := range lines {
		suffix := []byte(nil)
		if bytes.HasSuffix(line, []byte("\r")) {
			line, suffix = line[:len(line)-1], []byte("\r")
		}
		if !json.Valid(line) {
			lines[i] = append(Bytes(line), suffix...)
			continue
		}
		var value any
		decoder := json.NewDecoder(bytes.NewReader(line))
		decoder.UseNumber()
		if err := decoder.Decode(&value); err != nil {
			lines[i] = append(Bytes(line), suffix...)
			continue
		}
		encoded, err := json.Marshal(redactJSONValue(value))
		if err != nil {
			lines[i] = append(Bytes(line), suffix...)
			continue
		}
		lines[i] = append(encoded, suffix...)
	}
	return bytes.Join(lines, []byte("\n"))
}

func redactJSONValue(value any) any {
	switch v := value.(type) {
	case string:
		return String(v)
	case []any:
		for i := range v {
			v[i] = redactJSONValue(v[i])
		}
	case map[string]any:
		for key, item := range v {
			if text, ok := item.(string); ok && text != "" && sensitiveJSONKey.MatchString(key) {
				v[key] = "[REDACTED]"
			} else {
				v[key] = redactJSONValue(item)
			}
		}
	}
	return value
}
