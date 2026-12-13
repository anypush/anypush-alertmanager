// Package payload reads the webhook bodies of Prometheus Alertmanager (version 4) and Grafana alerting, whose
// body is a superset of Alertmanager's.
package payload

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// KV is a label or annotation set.
type KV map[string]string

// Keys returns the names, sorted.
func (kv KV) Keys() []string {
	out := make([]string, 0, len(kv))
	for k := range kv {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Alert is one alert of a notification.
type Alert struct {
	Status       string    `json:"status"`
	Labels       KV        `json:"labels"`
	Annotations  KV        `json:"annotations"`
	StartsAt     time.Time `json:"startsAt"`
	EndsAt       time.Time `json:"endsAt"`
	GeneratorURL string    `json:"generatorURL"`
	Fingerprint  string    `json:"fingerprint"`

	// Grafana only.
	SilenceURL   string             `json:"silenceURL,omitempty"`
	DashboardURL string             `json:"dashboardURL,omitempty"`
	PanelURL     string             `json:"panelURL,omitempty"`
	ImageURL     string             `json:"imageURL,omitempty"`
	Values       map[string]float64 `json:"values,omitempty"`
	ValueString  string             `json:"valueString,omitempty"`
}

// Firing says whether the alert fires.
func (a Alert) Firing() bool { return a.Status != "resolved" }

// Message is one webhook notification: one alert group.
type Message struct {
	Version           string  `json:"version"`
	GroupKey          string  `json:"groupKey"`
	TruncatedAlerts   int     `json:"truncatedAlerts"`
	Status            string  `json:"status"`
	Receiver          string  `json:"receiver"`
	GroupLabels       KV      `json:"groupLabels"`
	CommonLabels      KV      `json:"commonLabels"`
	CommonAnnotations KV      `json:"commonAnnotations"`
	ExternalURL       string  `json:"externalURL"`
	Alerts            []Alert `json:"alerts"`

	// Grafana only.
	OrgID   int64  `json:"orgId,omitempty"`
	Title   string `json:"title,omitempty"`
	State   string `json:"state,omitempty"`
	Message string `json:"message,omitempty"`
}

// Source names who sent it.
type Source string

// The two senders.
const (
	Alertmanager Source = "alertmanager"
	Grafana      Source = "grafana"
)

// MaxBody is the largest body the receiver takes.
const MaxBody = 1 << 20

// Parse reads a body.
func Parse(raw []byte) (*Message, error) {
	var m Message
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, errors.New("the body is not an Alertmanager or Grafana webhook: " + err.Error())
	}
	if m.GroupKey == "" {
		return nil, errors.New("the body has no groupKey: it is not an Alertmanager or Grafana webhook")
	}
	if m.Status != "firing" && m.Status != "resolved" {
		return nil, errors.New("the body's status is neither firing nor resolved")
	}
	if len(m.Alerts) == 0 {
		return nil, errors.New("the body has no alerts")
	}
	for i := range m.Alerts {
		if m.Alerts[i].Labels == nil {
			m.Alerts[i].Labels = KV{}
		}
		if m.Alerts[i].Annotations == nil {
			m.Alerts[i].Annotations = KV{}
		}
		if m.Alerts[i].Fingerprint == "" {
			m.Alerts[i].Fingerprint = LabelsFingerprint(m.Alerts[i].Labels)
		}
	}
	if m.GroupLabels == nil {
		m.GroupLabels = KV{}
	}
	if m.CommonLabels == nil {
		m.CommonLabels = KV{}
	}
	if m.CommonAnnotations == nil {
		m.CommonAnnotations = KV{}
	}
	return &m, nil
}

// Source says who sent the message: Grafana sets orgId and title, Alertmanager does neither.
func (m *Message) Source() Source {
	if m.OrgID != 0 || m.State != "" || m.Title != "" {
		return Grafana
	}
	for _, a := range m.Alerts {
		if a.SilenceURL != "" || a.DashboardURL != "" || a.ValueString != "" {
			return Grafana
		}
	}
	return Alertmanager
}

// Firing returns the alerts that fire.
func (m *Message) Firing() []Alert {
	var out []Alert
	for _, a := range m.Alerts {
		if a.Firing() {
			out = append(out, a)
		}
	}
	return out
}

// LabelsFingerprint is a stable hash of a label set.
func LabelsFingerprint(kv KV) string {
	h := sha256.New()
	for _, k := range kv.Keys() {
		h.Write([]byte(k))
		h.Write([]byte{0})
		h.Write([]byte(kv[k]))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// ContentHash identifies what a notification says, for dropping duplicates: the status, every alert's
// fingerprint and status, and how many were cut off.
func (m *Message) ContentHash() string {
	parts := make([]string, 0, len(m.Alerts))
	for _, a := range m.Alerts {
		parts = append(parts, a.Fingerprint+"="+a.Status)
	}
	sort.Strings(parts)
	h := sha256.Sum256([]byte(m.GroupKey + "|" + m.Status + "|" + strings.Join(parts, ",") + "|" + strconv.Itoa(m.TruncatedAlerts)))
	return hex.EncodeToString(h[:])[:24]
}

// FiringSet is the sorted fingerprints of the firing alerts.
func (m *Message) FiringSet() string {
	var fs []string
	for _, a := range m.Firing() {
		fs = append(fs, a.Fingerprint)
	}
	sort.Strings(fs)
	return strings.Join(fs, ",")
}

// Severity is the group's severity label, lower case, "" when absent or mixed.
func (m *Message) Severity() string {
	if s := m.CommonLabels["severity"]; s != "" {
		return strings.ToLower(s)
	}
	// Mixed: the highest one present.
	rank := map[string]int{"critical": 3, "page": 3, "error": 2, "warning": 2, "info": 1, "none": 0}
	best, br := "", -1
	for _, a := range m.Firing() {
		s := strings.ToLower(a.Labels["severity"])
		if r, ok := rank[s]; ok && r > br {
			best, br = s, r
		}
	}
	return best
}

// AlertName is the group's alertname, or the Grafana title's rule name.
func (m *Message) AlertName() string {
	if n := m.CommonLabels["alertname"]; n != "" {
		return n
	}
	if n := m.GroupLabels["alertname"]; n != "" {
		return n
	}
	names := map[string]bool{}
	for _, a := range m.Alerts {
		names[a.Labels["alertname"]] = true
	}
	if len(names) == 1 {
		for n := range names {
			if n != "" {
				return n
			}
		}
	}
	return "Alerts"
}

// Expr reads the PromQL expression out of a Prometheus generatorURL (…/graph?g0.expr=…).
func Expr(generatorURL string) string {
	u, err := url.Parse(generatorURL)
	if err != nil {
		return ""
	}
	return u.Query().Get("g0.expr")
}

// Earliest is when the earliest firing alert started.
func (m *Message) Earliest() time.Time {
	var t time.Time
	for _, a := range m.Firing() {
		if !a.StartsAt.IsZero() && (t.IsZero() || a.StartsAt.Before(t)) {
			t = a.StartsAt
		}
	}
	return t
}
