// Package metrics defines exitswitch's Prometheus metrics on a dedicated
// registry.
package metrics

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Swap results recorded in exitswitch_swaps_total{result}.
const (
	ResultSuccess      = "success"
	ResultGluetunError = "gluetun_error"
	ResultTimeout      = "timeout"
	ResultRefused      = "refused"
	ResultCanceled     = "canceled"
)

// Results lists every swap result label value, pre-initialized to zero.
var Results = []string{ResultSuccess, ResultGluetunError, ResultTimeout, ResultRefused, ResultCanceled}

// Metrics holds the registry and the exitswitch collectors.
type Metrics struct {
	Registry         *prometheus.Registry
	CurrentLocation  *prometheus.GaugeVec
	Swaps            *prometheus.CounterVec
	ReloadFailures   prometheus.Counter
	GluetunReachable prometheus.Gauge
}

// New builds the metrics on a fresh registry, with Go and process collectors.
func New() *Metrics {
	m := &Metrics{
		Registry: prometheus.NewRegistry(),
		CurrentLocation: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "exitswitch_current_location",
			Help: "1 for the location exitswitch last applied or verified, 0 for the other configured locations.",
		}, []string{"location"}),
		Swaps: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "exitswitch_swaps_total",
			Help: "Location swaps attempted, by result.",
		}, []string{"result"}),
		ReloadFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "exitswitch_config_reload_failures_total",
			Help: "Config reloads rejected because the new file was unreadable or invalid.",
		}),
		GluetunReachable: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "exitswitch_gluetun_reachable",
			Help: "1 if the last probe of gluetun's control server succeeded, else 0.",
		}),
	}
	m.Registry.MustRegister(
		m.CurrentLocation, m.Swaps, m.ReloadFailures, m.GluetunReachable,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	for _, r := range Results {
		m.Swaps.WithLabelValues(r)
	}
	return m
}

// SetCurrentLocation sets current to 1 and every other id to 0. Series for
// ids no longer configured are removed. current may be empty (unknown).
func (m *Metrics) SetCurrentLocation(ids []string, current string) {
	m.CurrentLocation.Reset()
	for _, id := range ids {
		m.CurrentLocation.WithLabelValues(id).Set(0)
	}
	if current != "" {
		m.CurrentLocation.WithLabelValues(current).Set(1)
	}
}

// Handler serves the registry in the Prometheus exposition format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{Registry: m.Registry})
}
