package wire

import "encoding/json"

type LocalText struct {
	ZH string `json:"zh"`
	EN string `json:"en"`
}

type Money struct {
	AmountMinor int64  `json:"amountMinor"`
	Currency    string `json:"currency"`
}

type OpsCredField struct {
	Key    string    `json:"key"`
	Label  LocalText `json:"label"`
	Secret bool      `json:"secret"`
}

type OpsToolView struct {
	Name  string    `json:"name"`
	Label LocalText `json:"label"`
	Risk  string    `json:"risk"`
}

type OpsCatalogEntry struct {
	ID           string         `json:"id"`
	Name         LocalText      `json:"name"`
	Blurb        LocalText      `json:"blurb"`
	Source       string         `json:"source"`
	AuthKind     string         `json:"authKind"`
	Fields       []OpsCredField `json:"fields"`
	Provides     []string       `json:"provides"`
	Tools        []OpsToolView  `json:"tools"`
	Help         LocalText      `json:"help"`
	CloudServers bool           `json:"cloudServers,omitempty"`
	PluginSource string         `json:"pluginSource,omitempty"`
	// Version and PreviewHash come with a new connection's entry and are sent
	// back with it.
	Version     string `json:"version,omitempty"`
	PreviewHash string `json:"previewHash,omitempty"`
}

// OpsCatalogItem is one service in the list of those that can be connected.
type OpsCatalogItem struct {
	ID     string    `json:"id"`
	Name   LocalText `json:"name"`
	Blurb  LocalText `json:"blurb"`
	Source string    `json:"source,omitempty"`
}

type OpsEgress struct {
	MachineID   string `json:"machineId"`
	MachineName string `json:"machineName"`
	Online      bool   `json:"online"`
}

type OpsPolicy struct {
	Read    string `json:"read"`
	Write   string `json:"write"`
	Cost    string `json:"cost"`
	Delete  string `json:"delete"`
	Unrated string `json:"unrated"`
}

type OpsPolicyAdjustment struct {
	Tier      string    `json:"tier"`
	Requested string    `json:"requested"`
	Applied   string    `json:"applied"`
	Message   LocalText `json:"message"`
}

type OpsConnection struct {
	PolicyAdjustment *OpsPolicyAdjustment `json:"policyAdjustment,omitempty"`
	Policy           OpsPolicy            `json:"policy"`
	PolicyEditable   bool                 `json:"policyEditable"`
	Access           string               `json:"access,omitempty"`
	ServiceID        string               `json:"serviceId"`
	CatalogID        string               `json:"catalogId"`
	Name             string               `json:"name"`
	Account          string               `json:"account"`
	Scope            string               `json:"scope"`
	Health           string               `json:"health"`
	HealthCode       string               `json:"healthCode,omitempty"`
	ExpiresAt        string               `json:"expiresAt,omitempty"`
	Egress           *OpsEgress           `json:"egress,omitempty"`
	Billing          *OpsBilling          `json:"billing,omitempty"`
	Resources        *OpsResources        `json:"resources,omitempty"`
	WriteMode        string               `json:"writeMode"`
	// Pending marks a connection listed before its service was asked: health,
	// costs and resources are not known yet.
	Pending bool `json:"pending,omitempty"`
}

func (c OpsConnection) MarshalJSON() ([]byte, error) {
	if c.Access == "not_allowed" {
		return json.Marshal(struct {
			Name   string    `json:"name"`
			Policy OpsPolicy `json:"policy"`
			Access string    `json:"access"`
		}{c.Name, c.Policy, c.Access})
	}
	type connection OpsConnection
	return json.Marshal(connection(c))
}

type OpsBillItem struct {
	Label  string `json:"label"`
	Amount Money  `json:"amount"`
}

type OpsBilling struct {
	Status      string        `json:"status"`
	Balance     *Money        `json:"balance,omitempty"`
	MonthToDate *Money        `json:"monthToDate,omitempty"`
	Forecast    *Money        `json:"forecast,omitempty"`
	LastMonth   *Money        `json:"lastMonth,omitempty"`
	Items       []OpsBillItem `json:"items,omitempty"`
	FetchedAt   string        `json:"fetchedAt"`
}

type OpsKindCount struct {
	Kind   string `json:"kind"`
	Status string `json:"status"`
	Count  *int   `json:"count,omitempty"`
}

type OpsResources struct {
	Kinds     []OpsKindCount `json:"kinds,omitempty"`
	Access    string         `json:"access,omitempty"`
	Name      string         `json:"name,omitempty"`
	Policy    *OpsPolicy     `json:"policy,omitempty"`
	Status    string         `json:"status"`
	Code      string         `json:"code,omitempty"`
	Total     int            `json:"total"`
	Rows      []OpsResource  `json:"rows"`
	Next      string         `json:"next,omitempty"`
	FetchedAt string         `json:"fetchedAt"`
	// Regions are the regions this answer read. Only a service that can list its
	// regions fills these four.
	Regions []OpsRegion `json:"regions,omitempty"`
	// OtherRegions is passed back to read regions not read yet.
	OtherRegions string `json:"otherRegions,omitempty"`
	// RegionsLeft is how many are not read yet, once the list is known.
	RegionsLeft int      `json:"regionsLeft,omitempty"`
	KindOptions []string `json:"kindOptions,omitempty"`
}

type OpsRegion struct {
	ID   string     `json:"id"`
	Name *LocalText `json:"name,omitempty"`
	// Status is ok, permission_denied or unreachable.
	Status string `json:"status"`
	Code   string `json:"code,omitempty"`
	Total  int    `json:"total"`
	// Next is this region's own next page.
	Next  string         `json:"next,omitempty"`
	Kinds []OpsKindCount `json:"kinds,omitempty"`
}

type OpsTerminal struct {
	State    string `json:"state"`
	ServerID string `json:"serverId,omitempty"`
	Kind     string `json:"kind,omitempty"`
	Address  string `json:"address"`
	Name     string `json:"name,omitempty"`
	Joinable bool   `json:"joinable"`
}

type OpsResource struct {
	Terminal        *OpsTerminal            `json:"terminal,omitempty"`
	PublicAddresses []string                `json:"publicAddresses,omitempty"`
	ID              string                  `json:"id"`
	Kind            string                  `json:"kind"`
	Name            string                  `json:"name"`
	State           string                  `json:"state"`
	Region          string                  `json:"region,omitempty"`
	Monthly         *Money                  `json:"monthly,omitempty"`
	Detail          string                  `json:"detail,omitempty"`
	DeviceID        string                  `json:"deviceId,omitempty"`
	KiteManaged     bool                    `json:"kiteManaged,omitempty"`
	Actions         []string                `json:"actions"`
	ActionCalls     []OpsResourceActionCall `json:"actionCalls,omitempty"`
}

type OpsResourceActionCall struct {
	Action    string          `json:"action"`
	Tool      string          `json:"tool"`
	Risk      string          `json:"risk"`
	Label     string          `json:"label"`
	Arguments json.RawMessage `json:"arguments"`
}

type OpsCallView struct {
	CallID       string      `json:"callId"`
	ServiceID    string      `json:"serviceId"`
	ServiceName  string      `json:"serviceName"`
	Tool         string      `json:"tool"`
	ToolLabel    string      `json:"toolLabel"`
	Risk         string      `json:"risk"`
	Status       string      `json:"status"`
	Code         string      `json:"code,omitempty"`
	Kind         string      `json:"kind"`
	Who          OpsActor    `json:"who"`
	Preview      *OpsPreview `json:"preview,omitempty"`
	PriorUnknown bool        `json:"priorUnknown,omitempty"`
	SettledBy    string      `json:"settledBy,omitempty"`
	CatalogID    string      `json:"catalogId,omitempty"`
	ServerID     string      `json:"serverId,omitempty"`
	CreatedAt    string      `json:"createdAt"`
	DecidedAt    string      `json:"decidedAt,omitempty"`
	FinishedAt   string      `json:"finishedAt,omitempty"`
	ExpiresAt    string      `json:"expiresAt,omitempty"`
	// InstallID and ConnectSite name the plugin and the account a connect card is about.
	InstallID   string     `json:"installId,omitempty"`
	ConnectSite *LocalText `json:"connectSite,omitempty"`
	// ConnectMethod is the way of connecting the requester asked for.
	ConnectMethod string `json:"connectMethod,omitempty"`
	// Credential 只在「请用户连接服务」的卡上有：智能体建议用的那份凭据（编号、名称、适用程度，没有值）。
	Credential *OpsCredentialRef `json:"credential,omitempty"`
}

// OpsCredentialRef 是卡上展示的一份凭据：Fit 为 matched（已标为该平台）或 untagged（没写平台）。
type OpsCredentialRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Fit  string `json:"fit"`
}

type OpsActor struct {
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	SessionID  string `json:"sessionId,omitempty"`
	ActionID   string `json:"actionId,omitempty"`
	ActionName string `json:"actionName,omitempty"`
	BotID      string `json:"botId,omitempty"`
	RunID      string `json:"runId,omitempty"`
	RunAt      string `json:"runAt,omitempty"`
	AppName    string `json:"appName,omitempty"`
}

type OpsQuote struct {
	BandwidthPer    string `json:"bandwidthPer,omitempty"`
	Unit            Money  `json:"unit"`
	Per             string `json:"per"`
	Bandwidth       *Money `json:"bandwidth,omitempty"`
	MonthlyEstimate *Money `json:"monthlyEstimate,omitempty"`
	RevalidatedAt   string `json:"revalidatedAt,omitempty"`
	// The three below bound what a run may spend before it is confirmed.
	MaxPerHour *Money           `json:"maxPerHour,omitempty"`
	Traffic    *OpsQuoteTraffic `json:"traffic,omitempty"`
	VendorTime string           `json:"vendorTime,omitempty"`
}

type OpsQuoteTraffic struct {
	UnitPerGB     Money `json:"unitPerGB"`
	BandwidthMbps int   `json:"bandwidthMbps"`
}

type OpsPreviewItem struct {
	Kind    string     `json:"kind"`
	Name    string     `json:"name"`
	Detail  *LocalText `json:"detail,omitempty"`
	Note    *LocalText `json:"note,omitempty"`
	Cost    *Money     `json:"cost,omitempty"`
	CostPer string     `json:"costPer,omitempty"`
	// ID, ParentID and Auto let a deletion be checked against what a run
	// created. They are not shown.
	ID       string `json:"id,omitempty"`
	ParentID string `json:"parentId,omitempty"`
	Auto     bool   `json:"auto,omitempty"`
}

type OpsPreview struct {
	Summary     LocalText        `json:"summary"`
	Lines       []LocalText      `json:"lines"`
	Quote       *OpsQuote        `json:"quote,omitempty"`
	Deletes     []OpsPreviewItem `json:"deletes,omitempty"`
	KeepsBilled []OpsPreviewItem `json:"keepsBilled,omitempty"`
	KeepsFree   []OpsPreviewItem `json:"keepsFree,omitempty"`
	Reason      string           `json:"reason,omitempty"`
	PreviewHash string           `json:"previewHash"`
}

type OpsNeedsConfirmation struct {
	Status      string      `json:"status"`
	CallID      string      `json:"callId"`
	DecisionIDs []string    `json:"decisionIds"`
	Preview     *OpsPreview `json:"preview"`
}

type OpsOverview struct {
	Connections []OpsConnection  `json:"connections"`
	Catalog     []OpsCatalogItem `json:"catalog,omitempty"`
	// Entries describes the connected services from their installed plugins. It
	// comes with a list that asked no service (probe false) or with the catalog.
	Entries []OpsCatalogEntry `json:"entries,omitempty"`
	// CatalogCode says why the services that can be connected were not read.
	CatalogCode string `json:"catalogCode,omitempty"`
}

type OpsCallsPage struct {
	Calls []OpsCallView `json:"calls"`
	Next  string        `json:"next,omitempty"`
}

type OpsReleasePreview struct {
	OpsPreview
	MonthToDate *Money    `json:"monthToDate,omitempty"`
	ServerName  string    `json:"serverName"`
	Provider    LocalText `json:"provider"`
}
