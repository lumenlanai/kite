package relay

import "github.com/prometheus/client_golang/prometheus"

func (a *App) Metrics() prometheus.Registerer {
	return a.metrics.reg
}
