package notify

import (
	"encoding/json"
	"sort"
	"strings"
)

// ChannelSubscription is one owner's subscription to an installed plugin that
// delivers notifications. It is the vendor-neutral core record stored in
// addon_notify_subscriptions.
type ChannelSubscription struct {
	Owner             string
	InstallID         string
	Enabled           bool
	Events            []OutboundEvent
	LastDeliveredAtMS int64
	LastErrorCode     string
	LastErrorMS       int64
	UpdatedAtMS       int64
	// SkippedCount counts deliveries not attempted while the channel was
	// backing off. It only grows.
	SkippedCount    int64
	LastSkippedAtMS int64
}

// SubscribedTo reports whether this subscription is enabled and includes ev.
func (s ChannelSubscription) SubscribedTo(ev OutboundEvent) bool {
	if !s.Enabled {
		return false
	}
	for _, e := range s.Events {
		if e == ev {
			return true
		}
	}
	return false
}

// ValidEvent parses raw and reports whether it names one of the four core events.
func ValidEvent(raw string) (OutboundEvent, bool) {
	ev := OutboundEvent(strings.TrimSpace(raw))
	return ev, ev.Valid()
}

// ParseOutboundEvents parses a comma-separated legacy event list, ignoring
// unknown or empty values and preserving a stable order.
func ParseOutboundEvents(raw string) []OutboundEvent {
	var out []OutboundEvent
	seen := map[OutboundEvent]bool{}
	for _, part := range strings.Split(raw, ",") {
		ev := OutboundEvent(strings.TrimSpace(part))
		if ev.Valid() && !seen[ev] {
			seen[ev] = true
			out = append(out, ev)
		}
	}
	return out
}

// JoinOutboundEvents renders events as the legacy comma-separated form.
func JoinOutboundEvents(events []OutboundEvent) string {
	keys := normalizeEvents(events)
	out := make([]string, len(keys))
	for i, ev := range keys {
		out[i] = string(ev)
	}
	return strings.Join(out, ",")
}

// MarshalOutboundEvents renders events as a JSON array. It returns "[]" for an
// empty set, never "null".
func MarshalOutboundEvents(events []OutboundEvent) string {
	keys := normalizeEvents(events)
	names := make([]string, len(keys))
	for i, ev := range keys {
		names[i] = string(ev)
	}
	raw, _ := json.Marshal(names)
	return string(raw)
}

// UnmarshalOutboundEvents reads a stored JSON array of event names.
func UnmarshalOutboundEvents(raw []byte) ([]OutboundEvent, error) {
	var names []string
	if len(raw) == 0 {
		return []OutboundEvent{}, nil
	}
	if err := json.Unmarshal(raw, &names); err != nil {
		return nil, err
	}
	events := make([]OutboundEvent, 0, len(names))
	seen := map[OutboundEvent]bool{}
	for _, name := range names {
		ev := OutboundEvent(name)
		if ev.Valid() && !seen[ev] {
			seen[ev] = true
			events = append(events, ev)
		}
	}
	return events, nil
}

// NormalizeOutboundEvents returns the known events in a stable order.
func NormalizeOutboundEvents(events []OutboundEvent) []OutboundEvent {
	return normalizeEvents(events)
}

func normalizeEvents(events []OutboundEvent) []OutboundEvent {
	seen := map[OutboundEvent]bool{}
	var out []OutboundEvent
	for _, ev := range events {
		if ev.Valid() && !seen[ev] {
			seen[ev] = true
			out = append(out, ev)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	if out == nil {
		out = []OutboundEvent{}
	}
	return out
}
