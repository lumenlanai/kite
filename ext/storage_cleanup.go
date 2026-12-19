package ext

import "time"

// StorageCleanup is the shared cleanup ticket. Authorization fields remain internal to the relay.
type StorageCleanup struct {
	Job                                         *StorageCleanupJob     `json:"job,omitempty"`
	ConfirmedAt                                 *time.Time             `json:"confirmedAt,omitempty"`
	ID                                          string                 `json:"id"`
	DecisionID                                  string                 `json:"decisionId"`
	Mode                                        string                 `json:"mode"`
	State                                       string                 `json:"state"`
	Items                                       []StorageFileItem      `json:"items"`
	Bytes                                       int64                  `json:"bytes"`
	ExternalRefsUnknown                         bool                   `json:"externalRefsUnknown"`
	ExpiresAt                                   time.Time              `json:"expiresAt"`
	CreatedAt                                   time.Time              `json:"createdAt"`
	Results                                     []StorageCleanupResult `json:"results"`
	Owner, ActorKind, ActorID, Hash, ConfirmKey string                 `json:"-"`
	Selections                                  []StorageSelection     `json:"selections"`
	// Group is last so the card's JSON still opens with the ticket id.
	Group *StorageCleanupGroup `json:"group,omitempty"`
}

// StorageCleanupGroup totals the tickets one machine removal raised for an
// account, which are confirmed or rejected together; a card shows these totals.
type StorageCleanupGroup struct {
	ID      string `json:"id"`
	Tickets int    `json:"tickets"`
	Items   int    `json:"items"`
	Bytes   int64  `json:"bytes"`
}
type StorageCleanupRetry struct {
	Done          bool       `json:"done,omitempty"`
	Attempts      int        `json:"attempts"`
	NextAttemptAt *time.Time `json:"nextAttemptAt,omitempty"`
	Exhausted     bool       `json:"exhausted,omitempty"`
	Error         string     `json:"error,omitempty"`
}
type StorageCleanupResult struct {
	FreedBytes    int64                `json:"freedBytes"`
	Attempts      int                  `json:"attempts"`
	NextAttemptAt *time.Time           `json:"nextAttemptAt,omitempty"`
	Exhausted     bool                 `json:"exhausted,omitempty"`
	Expiry        *StorageCleanupRetry `json:"expiry,omitempty"`
	Kind          string               `json:"kind"`
	ID            string               `json:"id"`
	Path          string               `json:"path"`
	Version       int                  `json:"version"`
	State         string               `json:"state"`
	Error         string               `json:"error,omitempty"`
}

type StorageListFile struct {
	StorageFileItem
	Name                 string    `json:"name"`
	UpdatedAt            time.Time `json:"updatedAt"`
	VersionCount         int       `json:"versionCount"`
	RefCount             int       `json:"refCount"`
	RefsComplete         *bool     `json:"refsComplete,omitempty"`
	DownloadPath         string    `json:"downloadPath,omitempty"`
	OldVersions          []int     `json:"oldVersions,omitempty"`
	OldBytes             int64     `json:"oldBytes,omitempty"`
	OldVersionsTruncated bool      `json:"oldVersionsTruncated,omitempty"`
}
type StorageFilePage struct {
	CurrentAssetBytes *int64            `json:"currentAssetBytes,omitempty"`
	Folders           []StorageFolder   `json:"folders"`
	Files             []StorageListFile `json:"files"`
	NextAfter         string            `json:"nextAfter,omitempty"`
}

// StorageFileMaxBytes is the maximum object size for a user upload.
const StorageFileMaxBytes int64 = 5_000_000_000
