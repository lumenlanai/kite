package ext

import (
	"context"
	"database/sql"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// ConfigProvider declares the environment keys a plugin reads in Configure.
type ConfigProvider interface {
	ConfigKeys() []string
}

// RelaySubcommand matches and runs an offline command before the relay starts.
type RelaySubcommand struct {
	Match func() bool
	Run   func()
}

type CommandProvider interface {
	Commands() []RelaySubcommand
}

// OfflineCommandProvider supplies subcommands that need core storage before the App starts.
type OfflineCommandProvider interface {
	OfflineCommands(OfflineStorageSource) []RelaySubcommand
}

type OfflineStorageSource interface {
	LoadOfflineStorage() (OfflineStorage, error)
	LoadTeamAdminStorage() (TeamAdminStorage, error)
	// NormalizeDSN applies the relay database password-file rule to dsn.
	NormalizeDSN(dsn, passwordFile string) (string, error)
	// BuildVersion returns the relay build version set at link time.
	BuildVersion() string
}

type OfflineStorage interface {
	Prod() bool
	// Open opens an independent store. The caller closes it using the returned function.
	Open(context.Context) (TrashStore, func(), error)
}

// TeamAdminStorage is the configuration and database source for offline team administration.
type TeamAdminStorage interface {
	Settings() DeploymentSettings
	DatabaseConfigured() bool
	Open(context.Context) (TeamAdminDB, func(), error)
}

type TeamAdminDB struct {
	DB *sql.DB
	// AuditTransaction initializes audit only when the command needs it.
	AuditTransaction func() (func(ctx context.Context, entry AuditEntry, mutate func(*sql.Tx) error) error, error)
}

// MetricsRegistrar registers the process-wide collectors of a compiled plugin.
type MetricsRegistrar interface {
	RegisterMetrics(Host)
}

// ServicePreparer is called after core repositories are ready and before Start.
type ServicePreparer interface {
	PrepareServices(Host)
}

// HostBinder is called when the runtime plugin instances receive their host.
type HostBinder interface {
	BindHost(Host)
}

// HostCacheCrosscuts registers participants in cache-related writes.
type HostCacheCrosscuts interface {
	WrapAccountWrite(scope func(ctx context.Context, owner string, fn func(context.Context) error) error)
	OnMachinesPurge(fn func())
}

// HostShutdownNotices registers callbacks after the core HTTP shutdown callbacks.
type HostShutdownNotices interface {
	RegisterOnShutdown(fn func())
}

type RuntimeDepsPreparer interface {
	PrepareRuntimeDeps(CoreEnv, *zap.Logger)
}

type PersistentDepsPreparer interface {
	PreparePersistentDeps(IdentityConfigurationSource, *sql.DB, ASRConfig, *zap.Logger)
}

// AppDeps contains dependencies prepared by plugins before the app starts.
type AppDeps struct {
	FirstParty      FirstPartyTickets
	AccountInternal AccountInternal
}

type PluginDepsLoader interface {
	LoadDeps(CoreEnv, *AppDeps, *zap.Logger)
}

type EditionServicePreparer interface {
	PrepareEditionServices(Host)
}

type CloudRuntimeHost interface {
	DesktopOperations() DesktopOperations
	SharedRelayRoutes() SharedRelayRoutes
	CloudRuntimeSettings() CloudRuntimeSettings
}

type OutboundServiceInstaller interface {
	InstallOutboundServices(Host)
}

type AppRunBinder interface {
	BindAppRuns(Host)
}

type ConfigValidator interface {
	ValidateConfig(CoreEnv) error
}

type IdentitySettingsProvider interface {
	DefaultIdentityConfiguration() IdentityConfiguration
}

type TierConfigWarner interface {
	WarnTierConfig(*zap.Logger, func(*zap.Logger, string))
}

// KeyReplyView supplies the wire presentation of a provider-specific key reply.
type KeyReplyView struct {
	State   string
	Reason  wire.KeySupportAccountReason
	Row     int
	Code    string
	Replace bool
	Failure wire.AgentKeyFailureCode
}

type KeyReplyProvider interface {
	KeyReplyView(code string) KeyReplyView
}

type KeyMachineInvalidator interface {
	InvalidateKeyMachines()
}

type AuthorizationCacheBinder interface {
	BindCA1(Host)
}
