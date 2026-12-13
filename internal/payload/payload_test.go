package payload

import (
	"os"
	"strings"
	"testing"
)

func load(t *testing.T, name string) *Message {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	m, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestAlertmanagerShape(t *testing.T) {
	m := load(t, "alertmanager.json")
	if m.Source() != Alertmanager || m.AlertName() != "HighLatency" || m.Severity() != "critical" || m.TruncatedAlerts != 3 {
		t.Fatalf("%v %q %q %d", m.Source(), m.AlertName(), m.Severity(), m.TruncatedAlerts)
	}
	if got := Expr(m.Alerts[0].GeneratorURL); got != "histogram_quantile(0.99, rate(http_duration_seconds_bucket[5m])) > 1" {
		t.Fatalf("expr %q", got)
	}
	if !m.Earliest().Equal(m.Alerts[0].StartsAt) {
		t.Fatal("earliest")
	}
	if m.FiringSet() != "a1b2c3d4e5f60718,b1b2c3d4e5f60718" {
		t.Fatalf("firing set %q", m.FiringSet())
	}
}

func TestGrafanaShape(t *testing.T) {
	m := load(t, "grafana.json")
	a := m.Alerts[0]
	if m.Source() != Grafana || m.OrgID != 1 || a.Values["A"] != 93.5 || a.PanelURL == "" || a.SilenceURL == "" {
		t.Fatalf("%+v", m)
	}
}

func TestContentHashIgnoresOrderButNotStatus(t *testing.T) {
	m := load(t, "alertmanager.json")
	h := m.ContentHash()
	m.Alerts[0], m.Alerts[1] = m.Alerts[1], m.Alerts[0]
	if m.ContentHash() != h {
		t.Fatal("order changed the hash")
	}
	m.Alerts[0].Status = "resolved"
	if m.ContentHash() == h {
		t.Fatal("a resolved alert did not change the hash")
	}
}

func TestParseRefusesOtherShapes(t *testing.T) {
	for name, body := range map[string]string{
		"not json":   `{`,
		"gotify":     `{"message":"hi","title":"x"}`,
		"no status":  `{"groupKey":"k","alerts":[{}]}`,
		"no alerts":  `{"groupKey":"k","status":"firing","alerts":[]}`,
		"bad status": `{"groupKey":"k","status":"pending","alerts":[{}]}`,
	} {
		if _, err := Parse([]byte(body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestMissingFingerprintIsDerivedFromLabels(t *testing.T) {
	m, err := Parse([]byte(`{"groupKey":"k","status":"firing","alerts":[{"labels":{"b":"2","a":"1"}},{"labels":{"a":"1","b":"2"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if m.Alerts[0].Fingerprint == "" || m.Alerts[0].Fingerprint != m.Alerts[1].Fingerprint {
		t.Fatalf("%q %q", m.Alerts[0].Fingerprint, m.Alerts[1].Fingerprint)
	}
}

func TestMixedSeverityTakesTheHighest(t *testing.T) {
	m, _ := Parse([]byte(`{"groupKey":"k","status":"firing","alerts":[{"labels":{"severity":"warning"}},{"labels":{"severity":"Critical"}}]}`))
	if m.Severity() != "critical" {
		t.Fatalf("%q", m.Severity())
	}
	if strings.Contains(m.AlertName(), "\x00") {
		t.Fatal()
	}
}

// Recorded from Grafana 13.3.3 in the rehearsal: a Grafana-managed rule through a webhook contact point.
func TestRecordedGrafana(t *testing.T) {
	m := load(t, "grafana-13.3.3-firing.json")
	a := m.Alerts[0]
	if m.Source() != Grafana || m.AlertName() != "CheckoutSlowGrafana" || m.Severity() != "critical" || m.OrgID != 1 {
		t.Fatalf("%v %q %q %d", m.Source(), m.AlertName(), m.Severity(), m.OrgID)
	}
	if a.Values["A"] != 2.4 || a.PanelURL == "" || a.SilenceURL == "" || a.ImageURL != "" || len(m.Firing()) != 1 {
		t.Fatalf("%+v", a)
	}
	if !strings.HasPrefix(m.GroupKey, "{}/{alertname=") {
		t.Fatalf("group key %q", m.GroupKey)
	}
	r := load(t, "grafana-13.3.3-resolved.json")
	if r.Status != "resolved" || len(r.Firing()) != 0 || r.GroupKey != m.GroupKey || r.ContentHash() == m.ContentHash() {
		t.Fatalf("resolved: %q %d %q", r.Status, len(r.Firing()), r.GroupKey)
	}
}

func TestRecordedAlertmanager(t *testing.T) {
	m := load(t, "alertmanager-0.35.1-firing.json")
	if m.Source() != Alertmanager || m.AlertName() != "HighLatency" || m.Severity() != "critical" {
		t.Fatalf("%v %q %q", m.Source(), m.AlertName(), m.Severity())
	}
	a := m.Alerts[0]
	if len(m.Firing()) != 1 || a.Fingerprint == "" || !strings.Contains(a.GeneratorURL, "g0.expr=") {
		t.Fatalf("%+v", a)
	}
	r := load(t, "alertmanager-0.35.1-resolved.json")
	if r.Status != "resolved" || len(r.Firing()) != 0 || r.GroupKey != m.GroupKey || r.ContentHash() == m.ContentHash() {
		t.Fatalf("resolved: %q %d %q", r.Status, len(r.Firing()), r.GroupKey)
	}
}
