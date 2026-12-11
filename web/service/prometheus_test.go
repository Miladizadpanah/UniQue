package service

import (
	"math"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// counterValue reads a counter through its own Write, so this test does not drag
// in prometheus/testutil's extra dependency.
func counterValue(c prometheus.Counter) float64 {
	m := &dto.Metric{}
	if err := c.Write(m); err != nil {
		return -1
	}
	return m.GetCounter().GetValue()
}

// The live hub died on this. `counter cannot decrease in value` is a PANIC in
// client_golang, it ran on the panel's cron goroutine, and it took the whole
// panel — and every inbound on the box — with it. The panel's traffic totals
// are ABSOLUTE and they go DOWN whenever an operator resets traffic, deletes an
// account or restores a backup, so the delta handed to a counter must never be
// negative. Two instances of the service share the default registry, so this
// also pins that a second register() does not panic.
func TestUpdatePanelGaugesSurvivesATrafficReset(t *testing.T) {
	p := &PrometheusService{}
	p.register()
	defer func() {
		p.ResetTrafficUp()
		p.ResetTrafficDown()
	}()

	// Progress normally first, so there is a delta.
	p.UpdatePanelGauges(1, 1000, 2000)
	p.UpdatePanelGauges(1, 1500, 2600)
	if got := counterValue(p.PanelTrafficUp.WithLabelValues("panel")); got != 1500 {
		t.Fatalf("up after two progressing ticks = %v, want 1500", got)
	}

	// The reset every operator performs: totals go back to zero. This is the
	// tick that panicked and killed the panel.
	p.UpdatePanelGauges(1, 100, 200)
	if got := counterValue(p.PanelTrafficUp.WithLabelValues("panel")); got != 100 {
		t.Fatalf("up after a reset = %v, want 100 (re-anchored, not negative)", got)
	}
	if got := counterValue(p.PanelTrafficDown.WithLabelValues("panel")); got != 200 {
		t.Fatalf("down after a reset = %v, want 200 (re-anchored, not negative)", got)
	}

	// And from the new anchor, a real progression is still counted.
	p.UpdatePanelGauges(1, 400, 500)
	if got := counterValue(p.PanelTrafficUp.WithLabelValues("panel")); got != 400 {
		t.Fatalf("up after the reset tick = %v, want 400", got)
	}
	if got := counterValue(p.PanelTrafficDown.WithLabelValues("panel")); got != 500 {
		t.Fatalf("down after the reset tick = %v, want 500", got)
	}
}

// A decrease that is not a full reset (an account deleted mid-flight, traffic
// rewritten) must not be handed to the counter negative either.
func TestUpdatePanelGaugesSurvivesAPartialDecrease(t *testing.T) {
	p := &PrometheusService{}
	p.register()
	defer func() {
		p.ResetTrafficUp()
		p.ResetTrafficDown()
	}()

	p.UpdatePanelGauges(1, math.MaxInt64/2, math.MaxInt64/2)
	p.UpdatePanelGauges(1, 10, 10)

	up := counterValue(p.PanelTrafficUp.WithLabelValues("panel"))
	if up != 10 {
		t.Fatalf("up after a partial decrease = %v, want 10 (re-anchored)", up)
	}
}

// A second service in the same binary must reuse the collectors rather than
// panic on "duplicate metrics collector registration attempted".
func TestPrometheusRegisterIsIdempotent(t *testing.T) {
	first := &PrometheusService{}
	first.register()
	second := &PrometheusService{}
	second.register()
	if first.PanelUp != second.PanelUp {
		t.Error("a second register built its own collector instead of reusing the registry's")
	}
}
