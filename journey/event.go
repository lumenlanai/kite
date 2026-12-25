// Package journey defines content-free customer lifecycle facts. It contains no
// prompts, terminal bytes, credentials, environment values or absolute file paths.
package journey

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
)

const SchemaVersion = 1
const DiagnosticRetention = 30 * 24 * time.Hour
const EventRetention = 90 * 24 * time.Hour

var ErrInvalid = errors.New("invalid journey event")
var identifier = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,128}$`)
var safeVersion = regexp.MustCompile(`(?:^|[^0-9])[vV]?([0-9]{1,6}\.[0-9]{1,6}\.[0-9]{1,6}(?:-[a-zA-Z0-9.-]{1,32})?)(?:$|[^0-9])`)

// Version extracts only a bounded version number, never arbitrary CLI output.
func Version(raw string) string {
	match := safeVersion.FindStringSubmatch(raw)
	if len(match) == 2 {
		return match[1]
	}
	return ""
}

var dimension = regexp.MustCompile(`^[a-zA-Z0-9_.:/ -]{0,128}$`)

type Attribution struct {
	Source         string `json:"source"`
	Medium         string `json:"medium,omitempty"`
	Campaign       string `json:"campaign,omitempty"`
	ContentID      string `json:"contentId,omitempty"`
	LandingPage    string `json:"landingPage,omitempty"`
	ReferrerDomain string `json:"referrerDomain,omitempty"`
}

type AgentCheck struct {
	Agent          string `json:"agent"`
	Found          bool   `json:"found"`
	Lookup         string `json:"lookup"`
	Wrapper        string `json:"wrapper"`
	Executable     string `json:"executable"`
	VersionStatus  string `json:"versionStatus"`
	Version        string `json:"version,omitempty"`
	Authentication string `json:"authentication"`
	DurationMS     int64  `json:"durationMs"`
}

type Scan struct {
	ID         string       `json:"id"`
	Trigger    string       `json:"trigger"`
	StartedAt  time.Time    `json:"startedAt"`
	FinishedAt time.Time    `json:"finishedAt"`
	Checks     []AgentCheck `json:"checks"`
}

type ScanSummary struct {
	Targets   int `json:"targets"`
	Found     int `json:"found"`
	VersionOK int `json:"versionOK"`
}

type Event struct {
	ID          string       `json:"id"`
	Schema      int          `json:"schema"`
	Sequence    uint64       `json:"sequence,omitempty"`
	Kind        string       `json:"kind"`
	Source      string       `json:"source"`
	Version     string       `json:"version,omitempty"`
	OccurredAt  time.Time    `json:"occurredAt"`
	ReceivedAt  time.Time    `json:"receivedAt,omitempty"`
	UserID      string       `json:"userId,omitempty"`
	VisitorID   string       `json:"visitorId,omitempty"`
	VisitID     string       `json:"visitId,omitempty"`
	MachineID   string       `json:"machineId,omitempty"`
	SessionID   string       `json:"sessionId,omitempty"`
	OperationID string       `json:"operationId,omitempty"`
	AttemptID   string       `json:"attemptId,omitempty"`
	OS          string       `json:"os,omitempty"`
	Arch        string       `json:"arch,omitempty"`
	Surface     string       `json:"surface,omitempty"`
	DeviceClass string       `json:"deviceClass,omitempty"`
	Status      string       `json:"status"`
	Reason      string       `json:"reason,omitempty"`
	Page        string       `json:"page,omitempty"`
	Attribution *Attribution `json:"attribution,omitempty"`
	ScanSummary *ScanSummary `json:"scanSummary,omitempty"`
	Scan        *Scan        `json:"scan,omitempty"`
	Dropped     uint64       `json:"dropped,omitempty"`
	ClockSkew   bool         `json:"clockSkew,omitempty"`
}

var kinds = words("visit product_use active install_command device_authorized machine_online machine_removed machine_merged scan_started scan_finished start_attempt start_received start_rejected daemon_received process_started terminal_ready first_frame interaction web_connected web_disconnected delivery_gap")
var statuses = words("accepted running completed denied failed unknown")
var sources = words("web www relay daemon")
var reasons = words("none unknown offline not_installed not_found not_executable version_timeout version_failed permission_denied scope_denied quota_exceeded concurrent_limit cooldown spawn_failed unsupported_agent unsupported_platform unsupported_wrapper terminal_timeout first_frame_timeout disconnected user_removed user_merged account_deleted invalid_request unavailable cancelled queue_full clock_skew")

// The agents a scan may report. The list of supported agents lives in wire,
// which imports this package and so registers its names here.
var scanAgents = words("claude codex opencode copilot qoder trae codebuddy kimi deepseek")

// RegisterAgents adds agent names a scan may report. Call it while initializing.
func RegisterAgents(names ...string) {
	for _, name := range names {
		scanAgents[name] = true
	}
}

// KnownAgent reports whether a scan may name this agent.
func KnownAgent(name string) bool { return scanAgents[name] }

const maxScanChecks = 128

func words(s string) map[string]bool {
	out := map[string]bool{}
	for _, v := range strings.Fields(s) {
		out[v] = true
	}
	return out
}
func ValidID(v string) bool { return identifier.MatchString(v) }
func KnownReason(v string) string {
	if v == "" || reasons[v] {
		return v
	}
	return "unknown"
}
func KnownKind(v string) bool { return kinds[v] }

// Validate rejects the entire fact on unknown structure. Receiver-owned identity,
// source and reception time must still be assigned at the authenticated boundary.
func (e Event) Validate() error { return e.ValidateWith(Vocabulary{}) }

// Vocabulary extends the existing allowlists for events produced by an installed edition.
// Reason aliases map application failure codes to the values kept in diagnostic records.
type Vocabulary struct {
	Kinds, Pages, Reasons []string
	ReasonAliases         map[string]string
}

type VocabularyProvider interface {
	JourneyVocabulary() Vocabulary
}

func (v Vocabulary) Reason(code string) string {
	if alias, ok := v.ReasonAliases[code]; ok {
		code = alias
	}
	if slices.Contains(v.Reasons, code) {
		return code
	}
	return KnownReason(code)
}

func (e Event) ValidateWith(v Vocabulary) error {
	if !ValidID(e.ID) || e.Schema != SchemaVersion || !(kinds[e.Kind] || slices.Contains(v.Kinds, e.Kind)) || !sources[e.Source] || !statuses[e.Status] || e.OccurredAt.IsZero() {
		return ErrInvalid
	}
	for _, v := range []string{e.UserID, e.VisitorID, e.VisitID, e.MachineID, e.SessionID, e.OperationID, e.AttemptID} {
		if v != "" && !ValidID(v) {
			return ErrInvalid
		}
	}
	for _, v := range []string{e.Version, e.OS, e.Arch, e.Surface, e.DeviceClass} {
		if !dimension.MatchString(v) {
			return ErrInvalid
		}
	}
	if e.Page != "" && !words("landing login fleet session device_authorization")[e.Page] && !slices.Contains(v.Pages, e.Page) {
		return ErrInvalid
	}
	if e.Reason != "" && !reasons[e.Reason] && !slices.Contains(v.Reasons, e.Reason) {
		return ErrInvalid
	}
	if e.Attribution != nil && !e.Attribution.Valid() {
		return ErrInvalid
	}
	if e.Scan != nil {
		if !ValidID(e.Scan.ID) || len(e.Scan.Checks) > maxScanChecks || e.Scan.StartedAt.IsZero() || e.Scan.FinishedAt.Before(e.Scan.StartedAt) {
			return ErrInvalid
		}
		if !words("startup manual install_refresh")[e.Scan.Trigger] {
			return ErrInvalid
		}
		for _, c := range e.Scan.Checks {
			if !scanAgents[c.Agent] || !words("path known_location not_found")[c.Lookup] || !words("exe cmd ps1 native unknown")[c.Wrapper] || !words("yes no unknown")[c.Executable] || !words("ok failed timeout not_checked")[c.VersionStatus] || !words("yes no unknown")[c.Authentication] || (c.Version != "" && Version(c.Version) != c.Version) || c.DurationMS < 0 || c.DurationMS > 120000 {
				return ErrInvalid
			}
		}
	}
	return nil
}
func (a Attribution) Valid() bool {
	for _, v := range []string{a.Source, a.Medium, a.Campaign, a.ContentID, a.LandingPage, a.ReferrerDomain} {
		if !dimension.MatchString(v) {
			return false
		}
	}
	return !strings.ContainsAny(a.LandingPage, "?#") && !strings.ContainsAny(a.ReferrerDomain, "/:?#@")
}
