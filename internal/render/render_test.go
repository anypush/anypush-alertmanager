package render

import (
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/anypush/anypush-alertmanager/internal/payload"
)

func fixture(t *testing.T, name string) *payload.Message {
	t.Helper()
	raw, err := os.ReadFile("../payload/testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	m, err := payload.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

var now = time.Date(2026, 12, 13, 10, 3, 30, 0, time.UTC)

func TestTitleLeadsWithTheNameAndCounts(t *testing.T) {
	m := fixture(t, "alertmanager.json")
	// 2 firing + 3 cut off by max_alerts.
	if got := Title(m); got != "HighLatency checkout (5)" {
		t.Fatalf("%q", got)
	}
	if strings.Contains(Title(m), "FIRING") {
		t.Fatal("FIRING in the title")
	}
}

func TestBodyShape(t *testing.T) {
	m := fixture(t, "alertmanager.json")
	body := Body(m, Context{Now: now})
	lines := strings.Split(body, "\n")
	if lines[0] != "critical, firing 3 min" || lines[1] != "p99 latency above 1 s" {
		t.Fatalf("head %q", lines[:2])
	}
	if !strings.Contains(body, "- instance=api-1:8080") || !strings.Contains(body, "and 3 more") {
		t.Fatalf("alerts missing:\n%s", body)
	}
	runbook := strings.Index(body, "https://runbooks.example.com/latency")
	gen := strings.Index(body, "http://prometheus:9090/graph")
	if runbook < 0 || gen < 0 || runbook > gen {
		t.Fatalf("runbook not first:\n%s", body)
	}
	for _, l := range lines {
		if strings.Contains(l, "http") && !strings.HasPrefix(l, "http") {
			t.Fatalf("a link shares a line: %q", l)
		}
	}
}

func TestGrafanaValue(t *testing.T) {
	m := fixture(t, "grafana.json")
	if b := Body(m, Context{Now: now}); !strings.Contains(strings.Split(b, "\n")[0], "93.5") {
		t.Fatalf("%q", b)
	}
}

func TestLongLabelsNeverCutALink(t *testing.T) {
	m := fixture(t, "alertmanager.json")
	m.CommonAnnotations["summary"] = strings.Repeat("word ", 2000)
	for i := range m.Alerts {
		m.Alerts[i].Labels["detail"] = strings.Repeat("x", 3000)
	}
	b := Body(m, Context{Now: now})
	if n := utf8.RuneCountInString(b); n > MaxMessage {
		t.Fatalf("%d > %d", n, MaxMessage)
	}
	if !strings.HasSuffix(b, m.Alerts[0].GeneratorURL) || !strings.Contains(b, "\nhttps://runbooks.example.com/latency\n") {
		t.Fatalf("links lost:\n%s", b[len(b)-400:])
	}
}

func TestAgainAfterAnAck(t *testing.T) {
	m := fixture(t, "alertmanager.json")
	b := Body(m, Context{Now: now, LastAckBy: "Sam", LastAckAt: now.Add(-40 * time.Minute)})
	if !strings.Contains(b, "Firing again. Sam acked it 40 min ago.") {
		t.Fatal(b)
	}
	b = Body(m, Context{Now: now, StillFor: 8 * time.Hour})
	if !strings.Contains(b, "Still firing after 8 h.") {
		t.Fatal(b)
	}
}

func TestDurationAndClip(t *testing.T) {
	for d, want := range map[time.Duration]string{-time.Second: "0 s", 45 * time.Second: "45 s", 3 * time.Minute: "3 min",
		125 * time.Minute: "2 h 5 min", 2 * time.Hour: "2 h", 72 * time.Hour: "3 d"} {
		if got := Duration(d); got != want {
			t.Errorf("%v: %q want %q", d, got, want)
		}
	}
	if got := Clip("one two three four", 12); got != "one two…" {
		t.Errorf("clip %q", got)
	}
	if got := Clip("ééééé", 3); utf8.RuneCountInString(got) != 3 {
		t.Errorf("clip runes %q", got)
	}
}

func TestResolved(t *testing.T) {
	m := fixture(t, "alertmanager.json")
	if got := Resolved(m, now.Add(-12*time.Minute), now); got != "Resolved after 12 min." {
		t.Fatal(got)
	}
}
