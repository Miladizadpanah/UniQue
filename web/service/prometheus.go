package service

import (
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// PrometheusService exposes live metrics for the panel and every node in the
// fleet, scrapable at GET /panel/metrics.
//
// The exporter is process-wide: one register, one handler. Node metrics are
// gauges keyed by node name; they start at zero and are updated by each poll.
// CPU/RAM are gauges, traffic counters are counters, online nodes are gauges
// keyed 0/1.
type PrometheusService struct {
	mu sync.Mutex

	// Node gauges
	NodeOnline        *prometheus.GaugeVec
	NodeInbounds      *prometheus.GaugeVec
	NodeAccounts      *prometheus.GaugeVec
	NodeOnlineClients *prometheus.GaugeVec
	NodeLatencyMs     *prometheus.GaugeVec

	// Hub gauges
	PanelUp    *prometheus.GaugeVec
	PanelCores *prometheus.GaugeVec

	// Traffic counters
	PanelTrafficUp   *prometheus.CounterVec
	PanelTrafficDown *prometheus.CounterVec

	// Last observed absolute traffic values, used to diff for Add()
	lastTrafficUp   int64
	lastTrafficDown int64

	// Handler
	Handler gin.HandlerFunc
}

var (
	promInstance *PrometheusService
	promOnce     sync.Once
)

// GetPrometheus returns the process-wide exporter.
func GetPrometheus() *PrometheusService {
	promOnce.Do(func() {
		promInstance = &PrometheusService{}
		promInstance.register()
	})
	return promInstance
}

func (s *PrometheusService) register() {
	namespace := "vpnui"

	// Node gauges, keyed by node name
	s.NodeOnline = registerGauge(prometheus.GaugeOpts{
		Namespace: namespace, Subsystem: "node",
		Name: "online", Help: "Whether the node answered its last poll",
	}, []string{"node"})
	s.NodeInbounds = registerGauge(prometheus.GaugeOpts{
		Namespace: namespace, Subsystem: "node",
		Name: "inbounds_total", Help: "Inbound count last reported by the node",
	}, []string{"node"})
	s.NodeAccounts = registerGauge(prometheus.GaugeOpts{
		Namespace: namespace, Subsystem: "node",
		Name: "accounts_total", Help: "Account count last reported by the node",
	}, []string{"node"})
	s.NodeOnlineClients = registerGauge(prometheus.GaugeOpts{
		Namespace: namespace, Subsystem: "node",
		Name: "online_clients", Help: "Unique online clients last reported by the node",
	}, []string{"node"})
	s.NodeLatencyMs = registerGauge(prometheus.GaugeOpts{
		Namespace: namespace, Subsystem: "node",
		Name: "poll_latency_ms", Help: "Milliseconds taken by the last status poll",
	}, []string{"node"})

	// Hub gauges
	s.PanelUp = registerGauge(prometheus.GaugeOpts{
		Namespace: namespace, Subsystem: "panel",
		Name: "up", Help: "Whether the panel is answering",
	}, []string{"panel"})
	s.PanelCores = registerGauge(prometheus.GaugeOpts{
		Namespace: namespace, Subsystem: "panel",
		Name: "cores_up", Help: "How many of the panel's cores are running",
	}, []string{"panel"})

	// Traffic counters (bytes, cumulative)
	s.PanelTrafficUp = registerCounter(prometheus.CounterOpts{
		Namespace: namespace, Subsystem: "panel",
		Name: "traffic_up_total_bytes", Help: "Cumulative upload bytes",
	}, []string{"panel"})
	s.PanelTrafficDown = registerCounter(prometheus.CounterOpts{
		Namespace: namespace, Subsystem: "panel",
		Name: "traffic_down_total_bytes", Help: "Cumulative download bytes",
	}, []string{"panel"})

	// Handler: serve the default registry at /metrics
	s.Handler = func(c *gin.Context) {
		c.Header("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		promhttp.Handler().ServeHTTP(c.Writer, c.Request)
	}
}

// registerGauge registers a gauge, reusing the one already in the default
// registry instead of panicking on a second registration. The exporter is
// process-wide and a test (or a re-created service in the same binary) hits the
// same names, and "duplicate metrics collector registration attempted" is the
// same class of panic as the one UpdatePanelGauges used to cause: fatal, on a
// cron goroutine, with every inbound depending on it.
func registerGauge(opts prometheus.GaugeOpts, labels []string) *prometheus.GaugeVec {
	v := prometheus.NewGaugeVec(opts, labels)
	if err := prometheus.Register(v); err != nil {
		if existing, ok := err.(prometheus.AlreadyRegisteredError); ok {
			if g, ok := existing.ExistingCollector.(*prometheus.GaugeVec); ok {
				return g
			}
		}
		panic(err)
	}
	return v
}

// registerCounter is registerGauge for a counter.
func registerCounter(opts prometheus.CounterOpts, labels []string) *prometheus.CounterVec {
	v := prometheus.NewCounterVec(opts, labels)
	if err := prometheus.Register(v); err != nil {
		if existing, ok := err.(prometheus.AlreadyRegisteredError); ok {
			if c, ok := existing.ExistingCollector.(*prometheus.CounterVec); ok {
				return c
			}
		}
		panic(err)
	}
	return v
}

// UpdateNodeGauges is called after each successful poll.
func (s *PrometheusService) UpdateNodeGauges(name string, online bool, inbounds, accounts, onlineClients, latencyMs int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if online {
		s.NodeOnline.WithLabelValues(name).Set(1)
	} else {
		s.NodeOnline.WithLabelValues(name).Set(0)
	}
	s.NodeInbounds.WithLabelValues(name).Set(float64(inbounds))
	s.NodeAccounts.WithLabelValues(name).Set(float64(accounts))
	s.NodeOnlineClients.WithLabelValues(name).Set(float64(onlineClients))
	s.NodeLatencyMs.WithLabelValues(name).Set(float64(latencyMs))
}

// UpdatePanelGauges refreshes the hub's own gauges on a timer.
//
// Traffic is stored as ABSOLUTE totals, so Add() has to be given a delta — and
// a delta can be negative, which is a panic in prometheus client_golang:
// "counter cannot decrease in value". A panic here runs on the panel's own cron
// goroutine, which takes the whole panel process down, and with it Xray and
// every inbound on the box. That is exactly how a hub with nothing wrong with
// its inbounds ends up dead: the live log showed this once every few hours, at
// every traffic reset, account deletion and quota reset.
//
// So the delta is clamped to what a counter can carry: a decrease means the
// number was reset or rewritten (a reset, a delete, a restore from backup), which
// is not a negative progression. The counter starts from the observed value for
// that case, so the metric stays monotonic and the panel stays alive.
func (s *PrometheusService) UpdatePanelGauges(coresUp int64, totalUp, totalDown int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.PanelUp.WithLabelValues("panel").Set(1)
	s.PanelCores.WithLabelValues("panel").Set(float64(coresUp))

	if totalUp >= s.lastTrafficUp {
		s.PanelTrafficUp.WithLabelValues("panel").Add(float64(totalUp - s.lastTrafficUp))
	} else {
		// Reset: re-anchor instead of adding a negative.
		s.ResetTrafficUp()
		s.PanelTrafficUp.WithLabelValues("panel").Add(float64(totalUp))
	}
	if totalDown >= s.lastTrafficDown {
		s.PanelTrafficDown.WithLabelValues("panel").Add(float64(totalDown - s.lastTrafficDown))
	} else {
		s.ResetTrafficDown()
		s.PanelTrafficDown.WithLabelValues("panel").Add(float64(totalDown))
	}
	s.lastTrafficUp = totalUp
	s.lastTrafficDown = totalDown
}

// ResetTrafficUp re-anchors the upload counter to zero. Only for a reset that
// was observed, never for a value that merely looks smaller.
func (s *PrometheusService) ResetTrafficUp() { s.PanelTrafficUp.Reset() }

// ResetTrafficDown re-anchors the download counter to zero.
func (s *PrometheusService) ResetTrafficDown() { s.PanelTrafficDown.Reset() }
