package ext

import (
	"context"
	"database/sql"
	"net/http"
	"net/netip"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

type CapacitySession struct {
	MachineID string
	Running   bool
}

type BillingStoreInputs struct {
	Host                 Host
	Configuration        IdentityConfigurationSource
	ContainersEnabled    bool
	ContainerPricePoints int
	Installed            bool
	Sessions             func() []CapacitySession
	Traffic              func() []TrafficUsageRow
	VisitSendQueues      func(visit func(kind, id string, queued, capacity int))
	Tier                 func(context.Context, string) string
	Usage                TrafficWindowReader
	Alert                func(AuditEntry, string)
	Account              AccountInternal
	Register             func(BillingStoreHooks)
}

type BillingStoreHooks struct {
	ContainerRuntime *ContainerRuntimeHooks
	PlatformEnabled  func(context.Context) (bool, error)
	AccountAnchor    func(context.Context, string) time.Time
	TrafficSample    func([]TrafficUsageRow)
}

type ContainerRuntimeHooks struct {
	Started         func(string) bool
	ProjectState    func(ContainerRecord) wire.ContainerState
	State           func(context.Context, ContainerRecord) (wire.ContainerState, error)
	RunDeadline     func(context.Context, ContainerRecord, ContainerDeadline, int64) error
	RestoreRuntime  func(context.Context, ContainerRecord) error
	AddFeatures     func(gin.H)
	AddStartDetails func(map[string]any)
	PlatformEnabled func(context.Context) (bool, error)
}

// AuditMutation commits the audit entry and a business change together.
type AuditMutation func(context.Context, AuditEntry, func(*sql.Tx) error) error

// BillingResourceSettings are the resource and account facts used by billing.
type BillingResourceSettings struct {
	ServersEnabled, ContainersEnabled, Team                   bool
	HostedClients, InputHosts                                 []string
	DeniedNetworks                                            []netip.Prefix
	Images                                                    map[string]string
	Model, Filing, Registry, KeytailURL, AccountURL, Audience string
}

type BillingAssemblyHost interface {
	BillingHostBindings(resources func() BillingResourceSettings) BillingHostBindings
	BillingResourceSettings() BillingResourceSettings
	BillingStoreInputs(installed bool) BillingStoreInputs
}

type CapacityMetricProvider interface {
	CapacityMetricGroup(ctx context.Context, actor string) string
}

type BillingHostBindings struct {
	Host           Host
	Codes          DeviceCodeHost
	Resources      func() BillingResourceSettings
	Account        AccountInternal
	AccountHTTP    *http.Client
	InstallEnv     func() map[string]string
	QuotaBroadcast func(wire.Frame, func(string) bool)
}
