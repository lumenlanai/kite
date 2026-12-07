package relay

import (
	"time"

	"github.com/lumenlanai/kite/internal/cnworkday"
)

var beijing = time.FixedZone("CST", 8*3600)

func deepseekPeakNotice(cal *cnworkday.Calendar, now time.Time, agent string) (map[string]any, bool) {
	if !isDSHVendor(agent) {
		return nil, false
	}
	now = now.In(beijing)
	workday, official := cal.Workday(now)
	if !workday {
		return nil, false
	}
	end := 0
	switch h := now.Hour(); {
	case h >= 9 && h < 12:
		end = 12
	case h >= 14 && h < 18:
		end = 18
	default:
		return nil, false
	}
	calendar := "weekday_rule"
	if official {
		calendar = "official"
	}
	return map[string]any{"nextOffPeakAt": time.Date(now.Year(), now.Month(), now.Day(), end, 0, 0, 0, beijing).Format(time.RFC3339), "calendar": calendar}, true
}

func (a *App) withPeakHoursNotice(res any, agent string) any {
	notice, peak := deepseekPeakNotice(a.workdays, a.agentAuth.now(), agent)
	if !peak {
		return res
	}
	m := decodeJournalResult(res)
	if len(m) == 0 {
		return res
	}
	out := make(map[string]any, len(m)+2)
	for k, v := range m {
		out[k] = v
	}
	warnings := []string{}
	switch existing := m["warnings"].(type) {
	case []string:
		warnings = append(warnings, existing...)
	case []any:
		for _, v := range existing {
			if s, ok := v.(string); ok {
				warnings = append(warnings, s)
			}
		}
	}
	found := false
	for _, w := range warnings {
		if w == "peak_hours" {
			found = true
		}
	}
	if !found {
		warnings = append(warnings, "peak_hours")
	}
	out["warnings"], out["peakHours"] = warnings, notice
	return out
}
