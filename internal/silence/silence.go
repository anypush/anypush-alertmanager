// Package silence speaks the Alertmanager API v2 for silences and alerts. Grafana's built-in Alertmanager serves
// the same API under /api/alertmanager/grafana/api/v2.
package silence

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Matcher is one equality matcher.
type Matcher struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	IsRegex bool   `json:"isRegex"`
	IsEqual bool   `json:"isEqual"`
}

// Silence is the API's silence.
type Silence struct {
	ID        string    `json:"id,omitempty"`
	Matchers  []Matcher `json:"matchers"`
	StartsAt  time.Time `json:"startsAt"`
	EndsAt    time.Time `json:"endsAt"`
	CreatedBy string    `json:"createdBy"`
	Comment   string    `json:"comment"`
	Status    *struct {
		State string `json:"state"` // active, pending, expired
	} `json:"status,omitempty"`
}

// API is one Alertmanager (or Grafana Alertmanager) API.
type API struct {
	Base      string // up to and including /api/v2
	Token     string // a bearer token (Grafana service account), optional
	User      string // basic auth, optional
	Pass      string
	UserAgent string
	HTTP      *http.Client
}

// ForAlertmanager is the API of an Alertmanager at base (its external URL).
func ForAlertmanager(base string) *API {
	return &API{Base: strings.TrimRight(base, "/") + "/api/v2", HTTP: &http.Client{Timeout: 15 * time.Second}}
}

// ForGrafana is the API of Grafana's built-in Alertmanager at base (Grafana's root URL).
func ForGrafana(base, token string) *API {
	return &API{Base: strings.TrimRight(base, "/") + "/api/alertmanager/grafana/api/v2", Token: token,
		HTTP: &http.Client{Timeout: 15 * time.Second}}
}

// StatusError is an HTTP answer that is not a success.
type StatusError struct {
	Status int
	Body   string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.Status, strings.TrimSpace(e.Body))
}

func (a *API) do(ctx context.Context, method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.Base+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if a.UserAgent != "" {
		req.Header.Set("User-Agent", a.UserAgent)
	}
	switch {
	case a.Token != "":
		req.Header.Set("Authorization", "Bearer "+a.Token)
	case a.User != "":
		req.SetBasicAuth(a.User, a.Pass)
	}
	res, err := a.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if res.StatusCode/100 != 2 {
		b := string(raw)
		if len(b) > 300 {
			b = b[:300]
		}
		return &StatusError{Status: res.StatusCode, Body: b}
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// Status checks that the API answers and lets this bridge read silences. It lists silences rather
// than asking /status: Grafana keeps /status behind alert.notifications.system-status:read, which a
// service account that may write silences does not need and often does not have.
func (a *API) Status(ctx context.Context) error {
	return a.do(ctx, http.MethodGet, "/silences", nil, nil)
}

// Create makes a silence, or updates the one with s.ID, and returns its id.
func (a *API) Create(ctx context.Context, s Silence) (string, error) {
	var out struct {
		SilenceID string `json:"silenceID"`
		ID        string `json:"id"`
	}
	s.Status = nil
	if err := a.do(ctx, http.MethodPost, "/silences", s, &out); err != nil {
		return "", err
	}
	if out.SilenceID != "" {
		return out.SilenceID, nil
	}
	if out.ID != "" {
		return out.ID, nil
	}
	return "", errors.New("the silence answer has no id")
}

// Get reads a silence.
func (a *API) Get(ctx context.Context, id string) (*Silence, error) {
	var s Silence
	if err := a.do(ctx, http.MethodGet, "/silence/"+url.PathEscape(id), nil, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// Expire ends a silence. One that is already gone or expired is not an error.
func (a *API) Expire(ctx context.Context, id string) error {
	err := a.do(ctx, http.MethodDelete, "/silence/"+url.PathEscape(id), nil, nil)
	var se *StatusError
	if errors.As(err, &se) && (se.Status == http.StatusNotFound || se.Status == http.StatusInternalServerError && strings.Contains(se.Body, "expired")) {
		return nil
	}
	return err
}

// Alert is the part of an alert the bridge reads from GET /alerts.
type Alert struct {
	Fingerprint string            `json:"fingerprint"`
	Labels      map[string]string `json:"labels"`
	Status      struct {
		State      string   `json:"state"` // active, suppressed, unprocessed
		SilencedBy []string `json:"silencedBy"`
	} `json:"status"`
}

// Alerts returns the alerts that match every matcher, silenced or not.
func (a *API) Alerts(ctx context.Context, ms []Matcher) ([]Alert, error) {
	q := url.Values{}
	for _, m := range ms {
		q.Add("filter", Format(m))
	}
	q.Set("active", "true")
	q.Set("silenced", "true")
	q.Set("inhibited", "true")
	var out []Alert
	if err := a.do(ctx, http.MethodGet, "/alerts?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// Format writes a matcher as the filter syntax: name="value", with the value quoted.
func Format(m Matcher) string {
	op := "="
	switch {
	case m.IsRegex && m.IsEqual:
		op = "=~"
	case m.IsRegex:
		op = "!~"
	case !m.IsEqual:
		op = "!="
	}
	v := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(m.Value)
	return m.Name + op + `"` + v + `"`
}

// Equal makes equality matchers for a label set, sorted by name. Labels with empty values are left out: they
// match an absent label, which is what the group had.
func Equal(labels map[string]string) []Matcher {
	names := make([]string, 0, len(labels))
	for k, v := range labels {
		if v != "" {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	out := make([]Matcher, 0, len(names))
	for _, k := range names {
		out = append(out, Matcher{Name: k, Value: labels[k], IsEqual: true})
	}
	return out
}
