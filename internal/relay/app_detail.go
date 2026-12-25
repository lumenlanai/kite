package relay

import (
	"encoding/json"
	"strings"
	"unicode"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

const (
	appDetailRunes     = 500
	appDetailCodeRunes = 128
)

// appDetail makes one refusal fit to show in an application, or nil when there
// is nothing to say beyond the code.
func appDetail(d wire.AppCallDetail) *wire.AppCallDetail {
	clean := func(text string, limit int) string {
		text = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) && r != '\n' {
				return -1
			}
			return r
		}, text)
		return mcpTrimRunes(strings.TrimSpace(redact.String(text)), limit)
	}
	d.Message = clean(d.Message, appDetailRunes)
	d.Field, d.Reason, d.VendorCode = clean(d.Field, appDetailCodeRunes), clean(d.Reason, appDetailCodeRunes), clean(d.VendorCode, appDetailCodeRunes)
	if d.Message+d.Field+d.Reason+d.VendorCode == "" {
		return nil
	}
	return &d
}

// appResultDetail reads the refusal out of a failed result. A plugin's result
// opens with the notice saying whose words follow; one without it is Kite's.
func appResultDetail(raw json.RawMessage) *wire.AppCallDetail {
	var result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		Structured json.RawMessage `json:"structuredContent"`
	}
	if json.Unmarshal(raw, &result) != nil || !result.IsError {
		return nil
	}
	// Each field is read alone: a plugin may use one of these names for something else.
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(result.Structured, &fields)
	field := func(name string) (text string) {
		_ = json.Unmarshal(fields[name], &text)
		return text
	}
	detail := wire.AppCallDetail{Source: "kite", Message: field("message"), Field: field("field"),
		Reason: field("reason"), VendorCode: field("vendorCode")}
	if len(result.Content) > 0 && isResultSource(result.Content[0].Text) {
		detail.Source, result.Content = "plugin", result.Content[1:]
	}
	if detail.Message == "" {
		texts := make([]string, 0, len(result.Content))
		for _, block := range result.Content {
			if block.Text != "" {
				texts = append(texts, block.Text)
			}
		}
		detail.Message = strings.Join(texts, "\n")
	}
	return appDetail(detail)
}

func isResultSource(text string) bool {
	for _, locale := range []agenttext.Locale{agenttext.ZH, agenttext.EN} {
		before, after, _ := strings.Cut(agenttext.T(locale, "mcp.result.source", agenttext.P{"name": "\n"}), "\n")
		if strings.HasPrefix(text, before) && strings.HasSuffix(text, after) {
			return true
		}
	}
	return false
}

// appDeniedDetail prefers what the plugin said over what Kite makes of it.
func appDeniedDetail(raw json.RawMessage, denied *wire.MCPServicesDenied) *wire.AppCallDetail {
	if detail := appResultDetail(raw); detail != nil {
		return detail
	}
	message := denied.Next
	if message == denied.Code {
		message = ""
	}
	return appDetail(wire.AppCallDetail{Source: "kite", Message: message, Field: denied.Field, Reason: denied.Reason, VendorCode: denied.VendorCode})
}

func appErrorDetail(err error) *wire.AppCallDetail {
	_, field, reason := appErrorCode(err)
	return appDetail(wire.AppCallDetail{Source: "kite", Field: field, Reason: reason})
}
