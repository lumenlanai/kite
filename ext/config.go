package ext

import "net/http"

// DeploymentSettings provides the edition-dependent settings used by relay core.
type DeploymentSettings interface {
	DefaultLocale() string
	ArchiveConfigured() bool
	OpenArchive() (ArchiveStore, error)
	WorkspaceOrigin() string
	WorkspaceEnvironment(map[string]string, string)
}

// DeploymentConfiguration is the subset of startup configuration an edition can set.
type DeploymentConfiguration struct {
	Environment              string
	Identity                 IdentityConfiguration
	Settings                 DeploymentSettings
	Tunnel                   TunnelConfiguration
	DisableDevelopmentAccess bool
}

type TunnelConfiguration struct {
	Domain, Mode, Host, Scheme string
	FirstPort, LastPort        int
	PortsPerMember             int
}

type DeploymentConfigurer interface {
	ConfigureDeployment(*DeploymentConfiguration, func(string) string) error
}

type EditionSettingsLoader interface {
	LoadEditionSettings(*DeploymentConfiguration)
}

// ConnectionRegistry provides the approved callback origins of connected apps.
type ConnectionRegistry interface {
	RedirectPrefixes(appID string) []string
}

type ServerProvisioningConfig struct {
	Enabled        bool
	ConsoleURL     string
	InstallBaseURL string
	Region         string
	SSHEgressCIDRs string
}

type ServerProvisioningSource interface {
	ServerProvisioningConfig() ServerProvisioningConfig
}

type CloudRuntimeSettings struct {
	StorageHistoryImport bool
	TeamPOVOperators     []string
	TeamPOVKey           string
	KnowledgeBodyHosts   []string
	ContainerModelURL    string
	ContainerSigner      ObjectSignerConfig
}

type PushGatewayConfig struct {
	Prod       bool
	Enabled    bool
	BaseURL    string
	Peer       string
	HMACSecret string
}

type PushGatewayConfigSource interface {
	PushGatewayConfig() PushGatewayConfig
}

type OutboundServiceConfig struct {
	WebAppBaseURL       string
	NotificationAPI     NotificationAPIConfig
	PlatformRetention   int
	ReadRetentionDays   int
	UnreadRetentionDays int
	Reports             ReporterConfig
	Push                *PushGatewayConfig
	PlatformPush        bool
}

func (c OutboundServiceConfig) NotificationsConfigured() bool {
	return c.NotificationAPI.BaseURL != "" && c.NotificationAPI.HMACSecret != ""
}

type NotificationConfigSource interface {
	NotificationAPIConfig() NotificationAPIConfig
	NotifyRetentionDays() int
}

type ObjectSignerConfig struct {
	Endpoint        string
	AccessKeyID     string
	AccessKeySecret string
	Bucket          string
}

type ASRConfig struct {
	Provider      string
	Endpoint      string
	Model         string
	AccessKey     string
	BrokerURL     string
	BrokerProduct string
	BrokerFeature string
	RatePerMinute int
	Burst         int
	MaxAudioBytes int64
	Language      string
	RetainAudio   bool
	AudioDir      string
}

type WebhookClient struct {
	Endpoint string
	HTTP     *http.Client
}

type EntitlementConfig struct {
	ProMachines         int
	ProConcurrent       int
	BaseMachines        int
	ProMaxConcurrent    int
	ProMonthlyTrafficGB int
	MaxMachines         int
	MaxConcurrent       int
	MaxMonthlyTrafficGB int
	MaxAddonTrafficMB   int
	GraceDays           int
}

type SecretServiceConfig struct {
	KeytailAPIURL string
	KeytailWebURL string
	KeytailAppID  string
}

type SecretServiceConfigSource interface {
	SecretServiceConfig() SecretServiceConfig
}

type IdentityConfiguration interface {
	AccountServiceURL() string
	Enabled() bool
	Connections() (ConnectionRegistry, error)
	ValidateServiceEndpoints(allowDevelopmentHTTP bool) error
	ProductionMissing() []string
	ValidateReportDestination() error
}

type IdentityConfigurationSource interface {
	IdentityConfiguration() IdentityConfiguration
}

// VoicePlatformConfig is the configuration for a device's platform voice provider.
type VoicePlatformConfig struct {
	TokenURL, StagesURL, Accounts, DefaultTZ string
	ClientKey, ClientKeyID                   string
}

// StorageInternalConfig configures the internal inventory and resolution listener.
type StorageInternalConfig struct {
	Addr, Origin              string
	PublicKey, KeyID, Service string
}

type PublicWebSettings struct {
	Origins                       []string
	InstallBaseURL, WebAppBaseURL string
	DevAllowAnyOrigin, Production bool
}

type NotificationAPIConfig struct {
	BaseURL, HMACSecret string
}
