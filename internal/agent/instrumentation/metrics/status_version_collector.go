package metrics

import "github.com/prometheus/client_golang/prometheus"

const (
	statusVersionGaugeName = "flightctl_device_status_version"
	statusVersionHelp      = "Agent-owned version of the last device status accepted by the server."
)

// StatusVersionCollector exposes the agent status version accepted by the server.
type StatusVersionCollector struct {
	version prometheus.Gauge
}

func NewStatusVersionCollector() *StatusVersionCollector {
	return &StatusVersionCollector{
		version: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: statusVersionGaugeName,
			Help: statusVersionHelp,
		}),
	}
}

// Observe records the status version accepted by the server.
func (c *StatusVersionCollector) Observe(version int64) {
	c.version.Set(float64(version))
}

func (c *StatusVersionCollector) Describe(ch chan<- *prometheus.Desc) {
	c.version.Describe(ch)
}

func (c *StatusVersionCollector) Collect(ch chan<- prometheus.Metric) {
	c.version.Collect(ch)
}
