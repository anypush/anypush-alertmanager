package bridge

import (
	"strings"
	"testing"

	"github.com/anypush/anypush-alertmanager/internal/metrics"
)

// The dashboard reads these with increase(): a series that first appears at 1 counts as no change,
// so the first ack after a start would be missing. Every series it reads must exist at zero.
func TestMetricsTheDashboardReadsStartAtZero(t *testing.T) {
	m := NewMetrics(metrics.New())
	var b strings.Builder
	m.Reg.Write(&b)
	out := b.String()
	for _, want := range []string{
		`anypush_alertmanager_answers_total{action="ack"} 0`,
		`anypush_alertmanager_outcomes_total{outcome="acked"} 0`,
		`anypush_alertmanager_outcomes_total{outcome="unanswered"} 0`,
		`anypush_alertmanager_time_to_acknowledge_seconds_count{severity="warning"} 0`,
		`anypush_alertmanager_time_to_acknowledge_seconds_bucket{severity="critical",le="+Inf"} 0`,
		`anypush_alertmanager_asks_total{severity="critical",how="asked"} 0`,
		`anypush_alertmanager_silences_total{op="created"} 0`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s", want)
		}
	}
}
