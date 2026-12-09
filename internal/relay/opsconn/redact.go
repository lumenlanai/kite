package opsconn

import (
	"bytes"
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/secretguard"
)

var hidden = agenttext.T(agenttext.ZH, "mcp.result.hidden", nil)

func credentialForms(values [][]byte) []string {
	seen := make(map[string]struct{})
	add := func(form string) {
		if form != "" {
			seen[form] = struct{}{}
			seen[strings.ReplaceAll(form, "/", `\/`)] = struct{}{}
		}
	}
	for _, value := range values {
		add(string(value))
		for _, variant := range secretguard.Variants(value) {
			add(string(variant.Data))
			clear(variant.Data)
		}
	}
	forms := make([]string, 0, len(seen))
	for form := range seen {
		forms = append(forms, form)
	}
	slices.SortFunc(forms, func(a, b string) int {
		if order := cmp.Compare(len(b), len(a)); order != 0 {
			return order
		}
		return cmp.Compare(a, b)
	})
	return forms
}

// Redact preserves the structure and numbers of decoded JSON values.
func Redact(value any, incompleteTail bool, credentials ...[]byte) any {
	forms := credentialForms(credentials)
	if len(forms) == 0 {
		return value
	}
	pairs := make([]string, 0, 2*len(forms))
	for _, form := range forms {
		pairs = append(pairs, form, hidden)
	}
	replace := strings.NewReplacer(pairs...)
	var walk func(any) any
	walk = func(value any) any {
		switch v := value.(type) {
		case string:
			if incompleteTail {
				v = trimCredentialTail(v, forms)
			}
			return replace.Replace(v)
		case []any:
			for i, item := range v {
				v[i] = walk(item)
			}
			return v
		case map[string]any:
			out := make(map[string]any, len(v))
			for key, item := range v {
				out[replace.Replace(key)] = walk(item)
			}
			return out
		case json.Number:
			if clean := replace.Replace(string(v)); clean != string(v) {
				return clean
			}
		}
		return value
	}
	return walk(value)
}

func trimCredentialTail(text string, forms []string) string {
	longest := 0
	for _, form := range forms {
		if strings.HasSuffix(text, form) {
			return text
		}
		for n := min(len(text), len(form)-1); n > longest; n-- {
			if strings.HasSuffix(text, form[:n]) {
				longest = n
				break
			}
		}
	}
	return text[:len(text)-longest]
}

func redactJSON(data []byte, credential *OpsCredential) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, errBadReply
	}
	var fields [][]byte
	credential.Visit(func(field []byte) { fields = append(fields, field) })
	return json.Marshal(Redact(value, false, fields...))
}
