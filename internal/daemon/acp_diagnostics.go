package daemon

import (
	"maps"
	"slices"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

const maxACPIgnoredKeys = 32

// These updates are accounted for by the contract and intentionally do not appear in the conversation.
var acpKnownIgnoredUpdates = map[string]bool{
	"available_commands_update": true,
	"current_mode_update":       true,
	"session_info_update":       true,
	"user_message_chunk":        true,
}

func (s *acpSession) acpDiagKey(prefix string, names ...string) string {
	var key strings.Builder
	key.WriteString(prefix)
	for _, name := range names {
		key.WriteByte(':')
		switch {
		case secretText(s.id, name) != name, len(name) == 0, len(name) > 48,
			strings.IndexFunc(name, func(r rune) bool {
				return !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' ||
					r == '_' || r == '.' || r == '/' || r == '-')
			}) >= 0:
			key.WriteString("other")
		default:
			key.WriteString(name)
		}
	}
	return key.String()
}

func (s *acpSession) ignoredShapeLocked(key string, count int) wire.ConvShape {
	version := s.permissionCLIVersion
	if version == "" {
		version = s.runtimeVersion
	}
	return wire.ConvShape{SessionID: s.id, Vendor: s.vendor, Version: version, RecordType: key, Count: count}
}

func (s *acpSession) countIgnoredLocked(key string) (first *wire.ConvShape) {
	if s.ignored == nil {
		s.ignored = make(map[string]int)
	}
	named := len(s.ignored)
	if s.ignored["other"] > 0 {
		named--
	}
	if s.ignored[key] == 0 && named >= maxACPIgnoredKeys-1 {
		key = "other"
	}
	s.ignored[key]++
	s.ignoredDirty = true
	if s.ignored[key] == 1 {
		s.ignoredSent[key] = 1
		c := s.ignoredShapeLocked(key, 1)
		return &c
	}
	return nil
}

func (s *acpSession) noteIgnored(keys ...string) {
	s.mu.Lock()
	if s.state == dshClosed || s.restoreReplaying.Load() {
		s.mu.Unlock()
		return
	}
	var shapes []wire.ConvShape
	for _, key := range keys {
		if first := s.countIgnoredLocked(key); first != nil {
			shapes = append(shapes, *first)
		}
	}
	s.mu.Unlock()
	for _, c := range shapes {
		s.reportShape(c)
	}
}

func (s *acpSession) backlogChangedLocked() {
	for _, key := range slices.Sorted(maps.Keys(s.ignored)) {
		count := s.ignored[key]
		if count != s.ignoredSent[key] {
			s.shapeBacklog = append(s.shapeBacklog, s.ignoredShapeLocked(key, count))
			s.ignoredSent[key] = count
		}
	}
	if s.ignoredDirty {
		s.saveStateLocked()
	}
}

func (s *acpSession) reportShape(c wire.ConvShape) {
	if s.noteConvShape != nil {
		s.noteConvShape(c)
		return
	}
	s.outConv(wire.TypeConvShape, c)
}

func (s *acpSession) reportRestoredShapes() {
	s.mu.Lock()
	shapes := make([]wire.ConvShape, 0, len(s.ignored))
	for _, key := range slices.Sorted(maps.Keys(s.ignored)) {
		count := s.ignored[key]
		shapes = append(shapes, s.ignoredShapeLocked(key, count))
		s.ignoredSent[key] = count
	}
	s.mu.Unlock()
	for _, c := range shapes {
		s.reportShape(c)
	}
}
