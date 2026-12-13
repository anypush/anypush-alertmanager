package picture

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/anypush/anypush-alertmanager/internal/payload"
	"github.com/anypush/anypush-alertmanager/internal/render"
)

// MaxImage is the largest picture fetched from Grafana or elsewhere.
const MaxImage = 5 << 20

// ErrNone means there is nothing to draw for this alert; it is not a failure.
var ErrNone = errors.New("no picture for this alert")

// Maker makes the picture for an alert group. It implements bridge.Pictures.
type Maker struct {
	Prometheus   *Prometheus // nil: no charts for Prometheus alerts
	GrafanaURL   string      // empty: the payload's externalURL
	GrafanaToken string      // a service account token, for the render API
	HTTP         *http.Client
	UserAgent    string
	Now          func() time.Time
	Window       time.Duration // default 1 h
}

// Picture returns PNG, JPEG or WebP bytes and their type.
func (mk *Maker) Picture(ctx context.Context, m *payload.Message) ([]byte, string, error) {
	data, ct, err := mk.picture(ctx, m)
	if errors.Is(err, ErrNone) {
		return nil, "", nil
	}
	return data, ct, err
}

func (mk *Maker) picture(ctx context.Context, m *payload.Message) ([]byte, string, error) {
	if m.Source() == payload.Grafana {
		return mk.grafana(ctx, m)
	}
	if mk.Prometheus == nil {
		return nil, "", ErrNone
	}
	data, err := mk.chart(ctx, m)
	if err != nil {
		return nil, "", err
	}
	return data, "image/png", nil
}

func (mk *Maker) now() time.Time {
	if mk.Now != nil {
		return mk.Now()
	}
	return time.Now()
}

// chart queries the rule's measured side over the last hour and draws it with the threshold.
func (mk *Maker) chart(ctx context.Context, m *payload.Message) ([]byte, error) {
	var expr string
	var firing []map[string]string
	for _, a := range m.Firing() {
		if expr == "" {
			expr = payload.Expr(a.GeneratorURL)
		}
		firing = append(firing, a.Labels)
	}
	if expr == "" {
		return nil, ErrNone
	}
	window := mk.Window
	if window <= 0 {
		window = time.Hour
	}
	end := mk.now()
	start := end.Add(-window)
	step := max(window/120, 15*time.Second)
	c := Chart{Title: render.Title(m), Start: start, End: end, Firing: m.Earliest(), Window: window}
	query := expr
	left, op, th, ok := Split(expr)
	if ok {
		query, c.Op, c.Threshold = left, op, &th
	}
	series, err := mk.Prometheus.Range(ctx, query, start, end, step)
	if err != nil {
		return nil, err
	}
	if len(series) == 0 {
		return nil, ErrNone
	}
	rankSeries(series, firing, op)
	c.Series = series
	c.Note = query
	if !ok {
		c.Note = "the rule's query as written: " + query
	}
	if n := len(series); n > MaxSeries {
		c.Note = fmt.Sprintf("%s (%d of %d series)", c.Note, MaxSeries, n)
	} else if n > 1 {
		c.Note = fmt.Sprintf("%s (%d series)", c.Note, n)
	}
	return Render(c)
}

// grafana uses the alert's imageURL when it has one, else the render API for its panel.
func (mk *Maker) grafana(ctx context.Context, m *payload.Message) ([]byte, string, error) {
	base := mk.GrafanaURL
	// The token goes only to the configured Grafana, never to an address the webhook names.
	token := mk.GrafanaToken
	if base == "" {
		base, token = m.ExternalURL, ""
	}
	gu, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil || gu.Host == "" {
		return nil, "", ErrNone
	}
	// Grafana writes its links with its root_url, the payload's externalURL. The bridge may reach the same Grafana
	// at another address (GRAFANA_URL, e.g. http://grafana:3000 in a compose network): a link on the root_url is
	// fetched there.
	var ext *url.URL
	if e, err := url.Parse(strings.TrimRight(m.ExternalURL, "/")); err == nil && e.Host != "" {
		ext = e
	}
	alerts := m.Firing()
	if len(alerts) == 0 {
		alerts = m.Alerts
	}
	for _, a := range alerts {
		if a.ImageURL == "" {
			continue
		}
		iu, err := url.Parse(a.ImageURL)
		if err != nil {
			continue
		}
		if own := rebase(gu, ext, iu); own != nil {
			return mk.fetch(ctx, own.String(), token)
		}
		if iu.Scheme == "https" {
			// External image storage (S3, GCS, Azure): fetched without Grafana's token.
			return mk.fetch(ctx, a.ImageURL, "")
		}
	}
	if token == "" {
		return nil, "", ErrNone
	}
	for _, a := range alerts {
		if u := renderURL(gu, ext, a.PanelURL); u != "" {
			return mk.fetch(ctx, u, token)
		}
	}
	return nil, "", ErrNone
}

// rebase returns u on base when u is an address of this Grafana: on base itself, or on its root_url ext (nil: none
// known). Anything else is nil.
func rebase(base, ext, u *url.URL) *url.URL {
	var from *url.URL
	switch {
	case u.Host == "" || (u.Host == base.Host && u.Scheme == base.Scheme):
		from = base
	case ext != nil && u.Host == ext.Host && u.Scheme == ext.Scheme:
		from = ext
	default:
		return nil
	}
	prefix := strings.TrimRight(from.Path, "/")
	path := u.Path
	if prefix != "" {
		rest, ok := strings.CutPrefix(path, prefix)
		if !ok || (rest != "" && !strings.HasPrefix(rest, "/")) {
			return nil
		}
		path = rest
	}
	out := *u
	out.Scheme, out.Host, out.User = base.Scheme, base.Host, nil
	out.Path = strings.TrimRight(base.Path, "/") + path
	out.RawPath = ""
	return &out
}

// renderURL turns a panel address (…/d/<uid>/<slug>?orgId=1&viewPanel=2) into its render address on base. The panel
// address is on base or on Grafana's root_url ext (nil: none known); one on another host is ignored.
func renderURL(base, ext *url.URL, panelURL string) string {
	if panelURL == "" {
		return ""
	}
	pu, err := url.Parse(panelURL)
	if err != nil {
		return ""
	}
	p := rebase(base, ext, pu)
	if p == nil {
		return ""
	}
	path := strings.TrimPrefix(p.Path, strings.TrimRight(base.Path, "/"))
	rest, ok := strings.CutPrefix(path, "/d/")
	if !ok {
		return ""
	}
	parts := strings.SplitN(rest, "/", 2)
	uid := parts[0]
	slug := "_"
	if len(parts) == 2 && parts[1] != "" {
		slug = parts[1]
	}
	panel := strings.TrimPrefix(p.Query().Get("viewPanel"), "panel-")
	if uid == "" || panel == "" {
		return ""
	}
	q := url.Values{"panelId": {panel}, "from": {"now-1h"}, "to": {"now"}, "width": {"1000"}, "height": {"500"},
		"tz": {"UTC"}}
	if org := p.Query().Get("orgId"); org != "" {
		q.Set("orgId", org)
	}
	u := *base
	u.Path = strings.TrimRight(base.Path, "/") + "/render/d-solo/" + url.PathEscape(uid) + "/" + url.PathEscape(slug)
	u.RawQuery = q.Encode()
	return u.String()
}

func (mk *Maker) fetch(ctx context.Context, u, token string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", mk.UserAgent)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	hc := *mk.HTTP
	// Follow a redirect only on the same host and scheme, so the token is never sent elsewhere or in the clear.
	hc.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if len(via) > 3 || r.URL.Host != via[0].URL.Host || r.URL.Scheme != via[0].URL.Scheme {
			return http.ErrUseLastResponse
		}
		return nil
	}
	res, err := hc.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("picture: HTTP %d from %s", res.StatusCode, req.URL.Host)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, MaxImage+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > MaxImage {
		return nil, "", errors.New("picture: larger than 5 MB")
	}
	ct := http.DetectContentType(data)
	switch ct {
	case "image/png", "image/jpeg", "image/webp":
		return data, ct, nil
	}
	return nil, "", fmt.Errorf("picture: %s is not an image", ct)
}
