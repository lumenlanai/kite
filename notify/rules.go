package notify

import (
	"encoding/json"
	"strings"
)

// Rules are selected when a notification service is assembled and apply to
// both new emissions and the public projection of records stored by older versions.
type Rules struct {
	Categories           map[Category]bool
	Classify             func(string) Category
	UrgentTypes          map[string]bool
	Target               func(typ, id string, payload json.RawMessage) (Target, bool)
	WebRoutes, AppRoutes map[string]string
}

type RulesProvider interface {
	NotificationRules() Rules
}

func (r Rules) ValidCategory(c Category) bool { return c.Valid() || r.Categories[c] }

func (r Rules) CategoryForType(typ string) Category {
	if r.Classify != nil {
		if category := r.Classify(typ); category != "" {
			return category
		}
	}
	return CategoryForType(typ)
}

func (r Rules) TargetFor(typ, id string, raw json.RawMessage) Target {
	if r.Target != nil {
		if target, ok := r.Target(typ, id, raw); ok {
			return target
		}
	}
	return TargetFor(typ, id, raw)
}

func (r Rules) WebRoute(t Target, root string) string {
	if route, ok := r.WebRoutes[t.Kind]; ok {
		return strings.TrimRight(root, "/") + route
	}
	return t.Route(root)
}

func (r Rules) AppRoute(t Target) string {
	if route, ok := r.AppRoutes[t.Kind]; ok {
		return route
	}
	return t.AppRoute()
}

func WithTarget(typ, id string, raw json.RawMessage) json.RawMessage {
	return (Rules{}).WithTarget(typ, id, raw)
}
