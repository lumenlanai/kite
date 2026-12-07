package ext

import (
	"context"
	"time"
)

// Journey provides the relay's journey queries and event recording.
type Journey interface {
	Query(ctx context.Context, q JourneyQuery) (JourneyPage, error)
	People(ctx context.Context, from, to time.Time, after string, limit int) (JourneyPeoplePage, error)
	Record(ctx context.Context, event JourneyEvent) error
}

type JourneyAttribution struct {
	Source         string `json:"source"`
	Medium         string `json:"medium,omitempty"`
	Campaign       string `json:"campaign,omitempty"`
	ContentID      string `json:"contentId,omitempty"`
	LandingPage    string `json:"landingPage,omitempty"`
	ReferrerDomain string `json:"referrerDomain,omitempty"`
}

type JourneyAgentCheck struct {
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

type JourneyScan struct {
	ID         string              `json:"id"`
	Trigger    string              `json:"trigger"`
	StartedAt  time.Time           `json:"startedAt"`
	FinishedAt time.Time           `json:"finishedAt"`
	Checks     []JourneyAgentCheck `json:"checks"`
}

type JourneyScanSummary struct {
	Targets   int `json:"targets"`
	Found     int `json:"found"`
	VersionOK int `json:"versionOK"`
}

type JourneyEvent struct {
	ID          string              `json:"id"`
	Schema      int                 `json:"schema"`
	Sequence    uint64              `json:"sequence,omitempty"`
	Kind        string              `json:"kind"`
	Source      string              `json:"source"`
	Version     string              `json:"version,omitempty"`
	OccurredAt  time.Time           `json:"occurredAt"`
	ReceivedAt  time.Time           `json:"receivedAt,omitempty"`
	UserID      string              `json:"userId,omitempty"`
	VisitorID   string              `json:"visitorId,omitempty"`
	VisitID     string              `json:"visitId,omitempty"`
	MachineID   string              `json:"machineId,omitempty"`
	SessionID   string              `json:"sessionId,omitempty"`
	OperationID string              `json:"operationId,omitempty"`
	AttemptID   string              `json:"attemptId,omitempty"`
	OS          string              `json:"os,omitempty"`
	Arch        string              `json:"arch,omitempty"`
	Surface     string              `json:"surface,omitempty"`
	DeviceClass string              `json:"deviceClass,omitempty"`
	Status      string              `json:"status"`
	Reason      string              `json:"reason,omitempty"`
	Page        string              `json:"page,omitempty"`
	Attribution *JourneyAttribution `json:"attribution,omitempty"`
	ScanSummary *JourneyScanSummary `json:"scanSummary,omitempty"`
	Scan        *JourneyScan        `json:"scan,omitempty"`
	Dropped     uint64              `json:"dropped,omitempty"`
	ClockSkew   bool                `json:"clockSkew,omitempty"`
}

type JourneyPage struct {
	Events            []JourneyEvent `json:"events"`
	HasMore           bool           `json:"hasMore"`
	CoverageStartedAt time.Time      `json:"coverageStartedAt"`
}

type JourneyPerson struct {
	UserID          string             `json:"userId"`
	FirstUsedAt     time.Time          `json:"firstUsedAt"`
	LastActiveAt    time.Time          `json:"lastActiveAt"`
	Attribution     JourneyAttribution `json:"attribution"`
	FirstUseQuality string             `json:"firstUseQuality"`
}

type JourneyPeoplePage struct {
	People            []JourneyPerson `json:"people"`
	HasMore           bool            `json:"hasMore"`
	NextCursor        string          `json:"nextCursor"`
	CoverageStartedAt time.Time       `json:"coverageStartedAt"`
}
