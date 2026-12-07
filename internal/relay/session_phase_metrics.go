package relay

import "github.com/prometheus/client_golang/prometheus"

var phaseRejectedEvents = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "kite_relay_session_phase_rejected_total",
	Help: "Session lifecycle events rejected because their phase or lifecycle identity is invalid.",
}, []string{"reason"})
