// Package metrics defines exitswitch's Prometheus metrics on a dedicated
// registry.
package metrics

import (
	"net/http"
	"sync"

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

// Reasons recorded in exitswitch_server_filter_fallbacks_total{reason}: why a
// swap could not compute the allowed hostnames and sent none.
const (
	FallbackSettings   = "gluetun_settings" // provider or VPN type unknown
	FallbackServerList = "server_list"      // servers file missing or unreadable
	FallbackNoMatch    = "no_match"         // no allowed server for the location
)

// FallbackReasons lists every fallback reason, pre-initialized to zero.
var FallbackReasons = []string{FallbackSettings, FallbackServerList, FallbackNoMatch}

// Metrics holds the registry and the exitswitch collectors.
type Metrics struct {
	Registry           *prometheus.Registry
	CurrentLocation    *prometheus.GaugeVec
	Swaps              *prometheus.CounterVec
	ReloadFailures     prometheus.Counter
	StateWriteFailures prometheus.Counter
	MismatchRetries    prometheus.Counter
	GluetunReachable   prometheus.Gauge
	FilterFallbacks    *prometheus.CounterVec

	currentMu    sync.Mutex      // serializes SetCurrentLocation
	currentKnown map[string]bool // location label values currently exported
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
		StateWriteFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "exitswitch_state_write_failures_total",
			Help: "Failed writes of the state file after gluetun accepted a swap.",
		}),
		MismatchRetries: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "exitswitch_swap_mismatch_retries_total",
			Help: "Reconnects requested because a swap's exit country was not one of the location's countries.",
		}),
		GluetunReachable: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "exitswitch_gluetun_reachable",
			Help: "1 if the last probe of gluetun's control server succeeded, else 0.",
		}),
		FilterFallbacks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "exitswitch_server_filter_fallbacks_total",
			Help: "Swaps sent without a hostname allow-list although gluetun.serversFile is set, by reason.",
		}, []string{"reason"}),
	}
	m.Registry.MustRegister(
		m.CurrentLocation, m.Swaps, m.ReloadFailures, m.StateWriteFailures, m.MismatchRetries, m.GluetunReachable, m.FilterFallbacks,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	for _, r := range Results {
		m.Swaps.WithLabelValues(r)
	}
	for _, r := range FallbackReasons {
		m.FilterFallbacks.WithLabelValues(r)
	}
	return m
}

// SetCurrentLocation sets current to 1 and every other id to 0. Series for
// ids no longer configured are removed. current may be empty (unknown).
// Calls are serialized and never reset the whole vector, so a scrape cannot
// observe an empty gauge mid-update.
func (m *Metrics) SetCurrentLocation(ids []string, current string) {
	m.currentMu.Lock()
	defer m.currentMu.Unlock()
	want := make(map[string]bool, len(ids)+1)
	for _, id := range ids {
		want[id] = true
	}
	if current != "" {
		want[current] = true
	}
	for id := range m.currentKnown {
		if !want[id] {
			m.CurrentLocation.DeleteLabelValues(id)
		}
	}
	for id := range want {
		if id != current {
			m.CurrentLocation.WithLabelValues(id).Set(0)
		}
	}
	if current != "" {
		m.CurrentLocation.WithLabelValues(current).Set(1)
	}
	m.currentKnown = want
}

// Handler serves the registry in the Prometheus exposition format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{Registry: m.Registry})
}
