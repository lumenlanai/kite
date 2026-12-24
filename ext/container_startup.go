package ext

import (
	"context"
	"database/sql"
	"time"

	"github.com/lumenlanai/kite/wire"
)

type StorageObject struct {
	Bucket    string `json:"bucket"`
	Key       string `json:"key"`
	VersionID string `json:"versionId"`
}

// Field order is the platform ObjectRef/Event/ObjectState wire contract.
type StorageEvent struct {
	ID            string        `json:"eventId"`
	ReservationID string        `json:"reservationId,omitempty"`
	AccountID     string        `json:"accountId"`
	RegistryID    string        `json:"registryId"`
	Object        StorageObject `json:"object"`
	Revision      int64         `json:"revision"`
	Present       bool          `json:"present"`
	Bytes         int64         `json:"actualBytes"`
	ETag          string        `json:"etag"`
	ObservedAt    time.Time     `json:"observedAt"`
	ResourceRef   string        `json:"resourceRef"`
}

// Container binding remains local; the existing broker accepts user_id/product.
type ContainerTicketRequest struct {
	AccountID string `json:"user_id"`
	Client    string `json:"product"`
	Subject   string `json:"-"`
	Purpose   string `json:"-"`
	MachineID string `json:"-"`
}

type ContainerModelTicket struct {
	Ticket           string                 `json:"ticket"`
	BaseURL          string                 `json:"baseUrl"`
	ExpiresAt        int64                  `json:"expiresAt"`
	UnattendedTicket string                 `json:"-"`
	Catalog          *wire.TeamModelCatalog `json:"-"`
	GitServices      []wire.TeamGitService  `json:"-"`
	GitIdentity      *wire.TeamGitIdentity  `json:"-"`
}

// ContainerWorkspaceAccess binds the owner's workspace storage operations.
type ContainerWorkspaceAccess struct {
	Ready     func() bool
	SetReady  func(bool)
	Available func() bool
	Prefixes  func(context.Context) (int, []byte, error)
	// Reserve returns a failure code and the platform's answer. A failure with a
	// nil answer means the edition itself refused this sequence number, and the
	// save continues with the next one.
	Reserve func(context.Context, []byte) (string, []byte, error)
	Bucket  func() string
	Record  func(context.Context, StorageEvent) error
	Delete  func(context.Context, string) error
	URL     func(context.Context, string) (string, error)
}

type ContainerObjectSigner interface {
	SignPut(context.Context, string, int64, string, time.Time) (string, map[string]string, error)
	SignGet(context.Context, string, time.Time) (string, error)
}

type ContainerModelIssuer interface {
	Issue(context.Context, ContainerTicketRequest) (ContainerModelTicket, error)
}

// ContainerStartup contains the edition's registrations for the core runtime.
type ContainerStartup struct {
	DB              *sql.DB
	Workspace       *ContainerWorkspaceAccess
	Signer          ContainerObjectSigner
	SignerEndpoint  string
	PlatformEnabled func(context.Context) (bool, error)
	IssueTickets    ContainerModelIssuer
	ForgetActivity  func(string)
	Admit           func(context.Context, ContainerRecord) error
	Charge          func(context.Context, ContainerRecord) error
	ConfigureRuns   func()
	// SavePause replaces the wait between two attempts at a save; nil waits for real.
	SavePause func(context.Context, time.Duration) error
	Ready     bool
}
