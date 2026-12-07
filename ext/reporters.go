package ext

import (
	"context"
	"time"

	"go.uber.org/zap"
)

type ReporterConfig struct {
	Release              string
	Environment          string
	OpsReportEnable      bool
	OpsMetricsBaseURL    string
	OpsMetricsHMACSecret string
	OpsMetricsPeer       string
	OpsFlushMaxBatch     int
	OpsFlushInterval     time.Duration
	OpsAnonSalt          string
	ExcReportEnable      bool
	ExcSampleRate        float64
}

type ReporterConfigSource interface {
	ReporterConfig() ReporterConfig
}

type StartupLoggerProvider interface {
	StartupLogger(ReporterConfig, *zap.Logger) (*zap.Logger, func(any))
}

type ReportTask struct {
	Every time.Duration
	Probe func(context.Context) (bool, error)
	Flush func(context.Context)
	Start func(context.Context)
}

type Reporters struct {
	Tasks       map[string]ReportTask
	DispatchOps func(context.Context, OpsEvent) error
	FlushAudit  func(context.Context) bool
}

type OpsEvent struct {
	Event     string         `json:"event"`
	EventTime time.Time      `json:"eventTime"`
	AnonID    string         `json:"anonId,omitempty"`
	Channel   string         `json:"channel,omitempty"`
	Page      string         `json:"page,omitempty"`
	ReportID  string         `json:"reportId"`
	Props     map[string]any `json:"props,omitempty"`
}
