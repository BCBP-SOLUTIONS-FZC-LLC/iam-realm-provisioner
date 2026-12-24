package metrics

import "github.com/prometheus/client_golang/prometheus"

// SetGaugeVec sets counts on a single-label GaugeVec, optionally resetting
// labels absent from counts so they disappear rather than being left at their
// previous values. Defined here (not in cmd/server/exporters.go) so callers
// outside this package never need to import the prometheus SDK directly —
// all prometheus types are encapsulated here, matching the Platform
// Observability Standard's requirement that metrics pass through the shared
// metrics layer.
func SetGaugeVec(vec *prometheus.GaugeVec, counts map[string]int64, reset bool) {
	if reset {
		vec.Reset()
	}
	for label, n := range counts {
		vec.WithLabelValues(label).Set(float64(n))
	}
}
