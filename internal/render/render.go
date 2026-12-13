// Package render words an alert group for a phone: a title that reads on a lock screen, then a body with the
// severity, the summary, the alerts and the links.
package render

import (
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/anypush/anypush-alertmanager/internal/payload"
)

// Limits of the relay.
const (
	MaxTitle   = 256
	MaxMessage = 4096
	MaxAlerts  = 5
)

// skipTitle are labels that never name a group in a title.
var skipTitle = map[string]bool{"alertname": true, "severity": true, "__alert_rule_uid__": true, "grafana_folder": true,
	"__name__": true, "prometheus": true, "job": false}

// Title is the alert name, up to two other group label values, and the count when above one:
// "HighLatency prod-eu api (3)".
func Title(m *payload.Message) string {
	parts := []string{m.AlertName()}
	labels := m.GroupLabels
	if len(labels) == 0 {
		labels = m.CommonLabels
	}
	n := 0
	for _, k := range preferred(labels) {
		if skipTitle[k] || labels[k] == "" || labels[k] == parts[0] {
			continue
		}
		parts = append(parts, labels[k])
		n++
		if n == 2 {
			break
		}
	}
	t := strings.Join(parts, " ")
	if c := len(m.Firing()) + m.TruncatedAlerts; c > 1 && m.Status == "firing" {
		t += fmt.Sprintf(" (%d)", c)
	}
	return Clip(t, MaxTitle)
}

// preferred orders label names: the ones that say where first.
func preferred(kv payload.KV) []string {
	order := map[string]int{"cluster": 0, "env": 1, "environment": 1, "namespace": 2, "service": 3, "job": 4, "instance": 5}
	keys := kv.Keys()
	sort.SliceStable(keys, func(i, j int) bool {
		oi, iok := order[keys[i]]
		oj, jok := order[keys[j]]
		switch {
		case iok && jok:
			return oi < oj
		case iok != jok:
			return iok
		}
		return keys[i] < keys[j]
	})
	return keys
}

// Context is what the body says beyond the payload.
type Context struct {
	Now       time.Time
	LastAckBy string        // who acked it the last time, when an ack ended and it fires again
	LastAckAt time.Time     // when that ack began
	StillFor  time.Duration // set when an ack ran its full length: "still firing after 8 h"
}

// Body is the question's text.
func Body(m *payload.Message, c Context) string {
	var b strings.Builder
	line1 := []string{}
	if s := m.Severity(); s != "" {
		line1 = append(line1, s)
	}
	if v := value(m); v != "" {
		line1 = append(line1, v)
	}
	if t := m.Earliest(); !t.IsZero() {
		line1 = append(line1, "firing "+Duration(c.Now.Sub(t)))
	}
	if len(line1) > 0 {
		b.WriteString(strings.Join(line1, ", "))
		b.WriteString("\n")
	}
	if c.StillFor > 0 {
		fmt.Fprintf(&b, "Still firing after %s.\n", Duration(c.StillFor))
	} else if c.LastAckBy != "" {
		fmt.Fprintf(&b, "Firing again. %s acked it %s ago.\n", c.LastAckBy, Duration(c.Now.Sub(c.LastAckAt)))
	}
	if s := summary(m); s != "" {
		b.WriteString(s)
		b.WriteString("\n")
	}
	firing := m.Firing()
	if len(firing) > 1 {
		diff := differing(firing)
		for i, a := range firing {
			if i == MaxAlerts {
				break
			}
			b.WriteString("- ")
			b.WriteString(describe(a, diff))
			b.WriteString("\n")
		}
		if more := max(0, len(firing)-MaxAlerts) + m.TruncatedAlerts; more > 0 {
			fmt.Fprintf(&b, "and %d more\n", more)
		}
	} else if m.TruncatedAlerts > 0 {
		fmt.Fprintf(&b, "and %d more\n", m.TruncatedAlerts)
	}
	// Links are kept whole: the text above them is cut to make room.
	var links []string
	room := MaxMessage / 2
	for _, l := range Links(m) {
		if n := utf8.RuneCountInString(l) + 1; n <= room {
			links = append(links, l)
			room -= n
		}
	}
	tail := strings.Join(links, "\n")
	text := strings.TrimRight(b.String(), "\n")
	if tail == "" {
		return ClipLines(text, MaxMessage)
	}
	if text == "" {
		return tail
	}
	return ClipLines(text, MaxMessage-utf8.RuneCountInString(tail)-1) + "\n" + tail
}

// value is the number that fired, from Grafana's values: "B=2.4".
func value(m *payload.Message) string {
	for _, a := range m.Firing() {
		if len(a.Values) == 0 {
			continue
		}
		keys := make([]string, 0, len(a.Values))
		for k := range a.Values {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := []string{}
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%s", k, num(a.Values[k])))
			if len(parts) == 2 {
				break
			}
		}
		return strings.Join(parts, " ")
	}
	return ""
}

func num(f float64) string {
	s := fmt.Sprintf("%.3g", f)
	if strings.Contains(s, "e") {
		return fmt.Sprintf("%g", f)
	}
	return s
}

func summary(m *payload.Message) string {
	for _, k := range []string{"summary", "description", "message"} {
		if v := strings.TrimSpace(m.CommonAnnotations[k]); v != "" {
			return v
		}
	}
	if f := m.Firing(); len(f) > 0 {
		for _, k := range []string{"summary", "description"} {
			if v := strings.TrimSpace(f[0].Annotations[k]); v != "" {
				return v
			}
		}
	}
	return ""
}

// differing returns the label names whose values differ inside the group, sorted.
func differing(as []payload.Alert) []string {
	vals := map[string]map[string]bool{}
	for _, a := range as {
		for k, v := range a.Labels {
			if vals[k] == nil {
				vals[k] = map[string]bool{}
			}
			vals[k][v] = true
		}
	}
	var out []string
	for k, vs := range vals {
		present := 0
		for _, a := range as {
			if _, ok := a.Labels[k]; ok {
				present++
			}
		}
		if len(vs) > 1 || present != len(as) {
			out = append(out, k)
		}
	}
	return preferred(toKV(out))
}

func toKV(names []string) payload.KV {
	kv := payload.KV{}
	for _, n := range names {
		kv[n] = "x"
	}
	return kv
}

func describe(a payload.Alert, diff []string) string {
	parts := []string{}
	for _, k := range diff {
		if v := a.Labels[k]; v != "" {
			parts = append(parts, k+"="+v)
		}
		if len(parts) == 3 {
			break
		}
	}
	if a.ValueString != "" && len(parts) == 0 {
		parts = append(parts, a.ValueString)
	}
	if len(parts) == 0 {
		return a.Fingerprint
	}
	return strings.Join(parts, " ")
}

// Links are the runbook first, then the dashboard, panel and source, each once.
func Links(m *payload.Message) []string {
	seen := map[string]bool{}
	var out []string
	add := func(u string) {
		if u == "" || seen[u] || !(strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://")) {
			return
		}
		seen[u] = true
		out = append(out, u)
	}
	add(m.CommonAnnotations["runbook_url"])
	f := m.Firing()
	if len(f) == 0 {
		f = m.Alerts
	}
	if len(f) > 0 {
		add(f[0].Annotations["runbook_url"])
		add(f[0].DashboardURL)
		add(f[0].PanelURL)
		add(f[0].GeneratorURL)
	}
	if len(out) > 3 {
		out = out[:3]
	}
	return out
}

// Duration says a length of time the way a person does: "45 s", "3 min", "2 h 5 min", "3 d".
func Duration(d time.Duration) string {
	switch {
	case d < 0:
		return "0 s"
	case d < time.Minute:
		return fmt.Sprintf("%d s", int(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d/time.Minute))
	case d < 48*time.Hour:
		h, m := int(d/time.Hour), int(d%time.Hour/time.Minute)
		if m == 0 {
			return fmt.Sprintf("%d h", h)
		}
		return fmt.Sprintf("%d h %d min", h, m)
	}
	return fmt.Sprintf("%d d", int(d/(24*time.Hour)))
}

// Clip cuts s to n characters at a word boundary, with an ellipsis.
func Clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)[:n-1]
	cut := string(r)
	if i := strings.LastIndexAny(cut, " \n"); i > len(cut)/2 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " \n") + "…"
}

// ClipLines cuts a body to n characters, dropping whole lines from the alert list before cutting into words, and
// never cutting a link.
func ClipLines(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	lines := strings.Split(s, "\n")
	var b strings.Builder
	for _, l := range lines {
		if utf8.RuneCountInString(b.String())+utf8.RuneCountInString(l)+2 > n {
			break
		}
		b.WriteString(l)
		b.WriteString("\n")
	}
	out := strings.TrimRight(b.String(), "\n")
	if out == "" {
		return Clip(s, n)
	}
	return out + "\n…"
}

// Resolved is the text of a resolved push: "Resolved after 12 min".
func Resolved(m *payload.Message, firingSince, now time.Time) string {
	if firingSince.IsZero() {
		return "Resolved."
	}
	return "Resolved after " + Duration(now.Sub(firingSince)) + "."
}
