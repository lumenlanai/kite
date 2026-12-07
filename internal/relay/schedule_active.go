package relay

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

type ActiveAccounts struct {
	mu       sync.Mutex
	hour     time.Time
	owners   map[string]struct{}
	previous int
	now      func() time.Time
	desc     *prometheus.Desc
}

func NewActiveAccounts(now func() time.Time) *ActiveAccounts {
	if now == nil {
		now = time.Now
	}
	return &ActiveAccounts{now: now, owners: map[string]struct{}{}, desc: prometheus.NewDesc("kite_relay_active_accounts_hour", "Distinct accounts with a user action in the previous hour.", nil, nil)}
}
func (a *ActiveAccounts) rotate(now time.Time) {
	h := now.UTC().Truncate(time.Hour)
	if a.hour.IsZero() {
		a.hour = h
		return
	}
	if h.After(a.hour) {
		if h.Sub(a.hour) == time.Hour {
			a.previous = len(a.owners)
		} else {
			a.previous = 0
		}
		a.hour = h
		a.owners = map[string]struct{}{}
	}
}
func (a *ActiveAccounts) Observe(owner string) {
	if owner == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rotate(a.now())
	a.owners[owner] = struct{}{}
}
func (a *ActiveAccounts) Describe(ch chan<- *prometheus.Desc) { ch <- a.desc }
func (a *ActiveAccounts) Collect(ch chan<- prometheus.Metric) {
	a.mu.Lock()
	a.rotate(a.now())
	v := a.previous
	a.mu.Unlock()
	ch <- prometheus.MustNewConstMetric(a.desc, prometheus.GaugeValue, float64(v))
}

var activeAccounts = NewActiveAccounts(nil)
