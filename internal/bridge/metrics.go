package bridge

import "github.com/anypush/anypush-alertmanager/internal/metrics"

// Metrics are the bridge's metrics.
type Metrics struct {
	Reg           *metrics.Registry
	Webhooks      *metrics.Vec
	Asks          *metrics.Vec
	Answers       *metrics.Vec
	Outcomes      *metrics.Vec
	TimeToAnswer  *metrics.Vec
	Open          *metrics.Vec
	SilencesOwned *metrics.Vec
	Silences      *metrics.Vec
	RelayErrors   *metrics.Vec
	Refresh       *metrics.Vec
	GrantValid    *metrics.Vec
	LastWebhook   *metrics.Vec
	LastWatchdog  *metrics.Vec
	Heartbeats    *metrics.Vec
	HookRuns      *metrics.Vec
	Dropped       *metrics.Vec
	RingLowered   *metrics.Vec
}

// NewMetrics registers the bridge's metrics.
func NewMetrics(r *metrics.Registry) *Metrics {
	const p = "anypush_alertmanager_"
	m := &Metrics{
		Reg:           r,
		Webhooks:      r.Counter(p+"webhook_requests_total", "Webhook requests by HTTP status code.", "code"),
		Asks:          r.Counter(p+"asks_total", "Alert groups sent to the phone, by severity and how.", "severity", "how"),
		Answers:       r.Counter(p+"answers_total", "Answers to the bridge's questions, by action.", "action"),
		Outcomes:      r.Counter(p+"outcomes_total", "Alert groups by how they ended: acked, snoozed, agent, unanswered, expired.", "outcome"),
		TimeToAnswer:  r.Histogram(p+"time_to_acknowledge_seconds", "Seconds from the question to its answer.", []float64{10, 30, 60, 120, 300, 600, 900, 1800, 3600, 7200}, "severity"),
		Open:          r.Gauge(p+"open_questions", "Questions waiting for an answer."),
		SilencesOwned: r.Gauge(p+"silences_owned", "Silences the bridge keeps for acks and snoozes."),
		Silences:      r.Counter(p+"silences_total", "Silence operations, by what was done.", "op"),
		RelayErrors:   r.Counter(p+"errors_total", "Failed calls, by where.", "where"),
		Refresh:       r.Counter(p+"token_refresh_failures_total", "Failed refreshes of the anypush connection."),
		GrantValid:    r.Gauge(p+"connected", "1 when the bridge's anypush connection works."),
		LastWebhook:   r.Gauge(p+"last_webhook_timestamp_seconds", "When the last webhook came."),
		LastWatchdog:  r.Gauge(p+"last_watchdog_timestamp_seconds", "When the last Watchdog alert came."),
		Heartbeats:    r.Counter(p+"heartbeats_total", "Heartbeats passed to the watchdog channel."),
		HookRuns:      r.Counter(p+"hook_runs_total", "Agent hook runs, by result.", "result"),
		Dropped:       r.Counter(p+"notifications_dropped_total", "Notifications not acted on, by why.", "why"),
		RingLowered:   r.Counter(p+"ring_lowered_total", "Questions that were to ring and did not, because of the person's settings."),
	}
	// The first ack after a start must show on the dashboard: start every series it reads at zero.
	sets := func(vals ...string) [][]string {
		out := make([][]string, len(vals))
		for i, v := range vals {
			out[i] = []string{v}
		}
		return out
	}
	severities := []string{"critical", "page", "warning", "error", "info", "other"}
	m.Answers.Init(sets("ack", "snooze", "instruction")...)
	m.Outcomes.Init(sets("acked", "snoozed", "agent", "unanswered", "expired")...)
	m.TimeToAnswer.Init(sets(severities...)...)
	for _, s := range severities {
		for _, how := range []string{"asked", "notify", "digest", "replaced"} {
			m.Asks.Init([]string{s, how})
		}
	}
	m.Asks.Init([]string{"other", "digest_sent"})
	m.Silences.Init(sets("created", "extended", "expired_resolved")...)
	return m
}
