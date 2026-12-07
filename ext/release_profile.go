package ext

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/wire"
)

type ReleaseProfile struct {
	Owner            string    `json:"-"`
	Product          string    `json:"product"`
	DisplayName      string    `json:"displayName"`
	Repo             string    `json:"repo,omitempty"`
	Machine          string    `json:"machine"`
	Entry            string    `json:"entry"`
	ScriptPath       string    `json:"scriptPath,omitempty"`
	HasCanary        bool      `json:"hasCanary"`
	DocsGate         bool      `json:"docsGate"`
	Disabled         bool      `json:"disabled,omitempty"`
	ObserveMins      int       `json:"observeMinutes"`
	ReviewProject    string    `json:"flickerProject,omitempty"`
	RequireReview    *bool     `json:"acceptanceGate,omitempty"`
	RequiredChecks   []string  `json:"requiredChecks,omitempty"`
	DocsCheck        string    `json:"docsCheck,omitempty"`
	MilestoneProject string    `json:"robinProject,omitempty"`
	UpdatedAt        time.Time `json:"updatedAt"`
}

type ReleaseOwnedRecord[T any] struct {
	Value T      `json:"value"`
	Owner string `json:"owner"`
}

func ReleaseProfileKey(owner, product string) string { return owner + "\x00" + product }

type ReleaseProfiles interface {
	StoreReleaseProfile(context.Context, ReleaseProfile) error
	LoadReleaseProfile(ctx context.Context, owner, product string) (ReleaseProfile, bool, error)
	LoadReleaseProfiles(ctx context.Context, owner string) ([]ReleaseProfile, error)
}

type MemoryReleaseProfiles interface {
	ReleaseProfiles
	DeleteReleaseProfiles(owner string)
}

type SQLReleaseProfiles interface {
	ReleaseProfiles
	SQLConnection
}

type ReleaseJobFrames interface {
	SendToDaemon(machineID string, frame wire.Frame) bool
	DaemonSupportsReleaseJob(machineID string) bool
}

type ReleaseAssembly struct {
	Enabled                bool
	ProfileCount           int
	ProfileRepository      ReleaseProfiles
	GitHubToken, GitHubAPI string
	Queue                  LifecycleQueue
	Frames                 ReleaseJobFrames
}

type ReleaseAssemblyHost interface {
	ReleaseAssembly() ReleaseAssembly
	RegisterReleaseJobStatus(func(string, wire.JobStatus))
}
