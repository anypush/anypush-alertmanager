package picture

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/png"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/anypush/anypush-alertmanager/internal/payload"
)

func TestSplit(t *testing.T) {
	for in, want := range map[string]string{
		`histogram_quantile(0.99, sum by (le) (rate(http_duration_seconds_bucket[5m]))) > 1`: `histogram_quantile(0.99, sum(rate(http_duration_seconds_bucket[5m])) by(le))|>|1`,
		`up == 0`:                        `up|==|0`,
		`0.2 > free_ratio`:               `free_ratio|<|0.2`,
		`errors > 5 and on() hour() > 8`: `errors|>|5`,
	} {
		l, op, n, ok := Split(in)
		got := fmt.Sprintf("%s|%s|%g", l, op, n)
		if !ok || got != want {
			t.Errorf("%s: %q %v, want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{`a > b`, `up`, `rate(x[5m]) > bool 1`, `{{`} {
		if _, _, _, ok := Split(in); ok {
			t.Errorf("%s: split", in)
		}
	}
}

var now = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

func sample() Chart {
	th := 1.0
	c := Chart{Title: "HighLatency checkout (2)", Op: ">", Threshold: &th, Start: now.Add(-time.Hour), End: now,
		Firing: now.Add(-14 * time.Minute), Note: "histogram_quantile(0.99, rate(http_duration_seconds_bucket[5m])) (2 series)"}
	for s := 0; s < 2; s++ {
		ser := Series{Name: fmt.Sprintf("instance=api-%d:8080", s+1)}
		for i := 0; i <= 120; i++ {
			v := 0.35 + 0.05*math.Sin(float64(i)/7+float64(s))
			if i > 92 {
				v = 0.35 + float64(i-92)*0.075 - float64(s)*0.3
			}
			ser.Points = append(ser.Points, Point{T: now.Add(-time.Hour + time.Duration(i)*30*time.Second), V: v})
		}
		c.Series = append(c.Series, ser)
	}
	return c
}

func TestChartIsSmallAndShowsTheThreshold(t *testing.T) {
	data, err := Render(sample())
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > 100<<10 {
		t.Fatalf("%d bytes", len(data))
	}
	if out := os.Getenv("CHART_OUT"); out != "" {
		_ = os.WriteFile(out, data, 0o644)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds().Dx() != 1000 || img.Bounds().Dy() != 500 {
		t.Fatal(img.Bounds())
	}
	red, blue := 0, 0
	for y := 0; y < 500; y++ {
		for x := 0; x < 1000; x++ {
			r, g, b, _ := img.At(x, y).RGBA()
			switch {
			case r>>8 == 0xdc && g>>8 == 0x3c && b>>8 == 0x3d:
				red++
			case r>>8 == 0x25 && g>>8 == 0x7d && b>>8 == 0xe0:
				blue++
			}
		}
	}
	if red < 500 || blue < 500 {
		t.Fatalf("threshold %d px, lines %d px", red, blue)
	}
}

func TestNoSamplesIsAnError(t *testing.T) {
	if _, err := Render(Chart{Start: now.Add(-time.Hour), End: now}); err == nil {
		t.Fatal("drew nothing")
	}
}

func amMessage(gen string) *payload.Message {
	raw := fmt.Sprintf(`{"groupKey":"k","status":"firing","groupLabels":{"alertname":"HighLatency"},"alerts":[{"status":"firing",
		"labels":{"alertname":"HighLatency","instance":"a"},"startsAt":%q,"generatorURL":%q}]}`,
		now.Add(-10*time.Minute).Format(time.RFC3339), gen)
	m, err := payload.Parse([]byte(raw))
	if err != nil {
		panic(err)
	}
	return m
}

func TestPrometheusChartQueriesTheLeftSide(t *testing.T) {
	var got url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query()
		var vals [][2]any
		for i := 0; i < 60; i++ {
			vals = append(vals, [2]any{float64(now.Add(-time.Hour).Unix() + int64(i*60)), fmt.Sprint(0.5 + float64(i)/60)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "matrix",
			"result": []any{map[string]any{"metric": map[string]string{"instance": "a"}, "values": vals}}}})
	}))
	defer srv.Close()
	mk := &Maker{Prometheus: &Prometheus{URL: srv.URL, HTTP: srv.Client()}, HTTP: srv.Client(), Now: func() time.Time { return now }}
	gen := "http://prom:9090/graph?g0.expr=" + url.QueryEscape("rate(errors_total[5m]) > 1")
	data, ct, err := mk.Picture(context.Background(), amMessage(gen))
	if err != nil || ct != "image/png" || len(data) == 0 {
		t.Fatalf("%v %q %d", err, ct, len(data))
	}
	if got.Get("query") != "rate(errors_total[5m])" || got.Get("step") != "30" {
		t.Fatalf("query %v", got)
	}
	// No expression: no picture, no error.
	data, _, err = mk.Picture(context.Background(), amMessage(""))
	if err != nil || data != nil {
		t.Fatalf("%v %d", err, len(data))
	}
}

func TestRenderURL(t *testing.T) {
	base, _ := url.Parse("https://grafana.example.com/grafana")
	for in, want := range map[string]string{
		"https://grafana.example.com/grafana/d/abc/latency?orgId=1&viewPanel=2":     "https://grafana.example.com/grafana/render/d-solo/abc/latency?from=now-1h&height=500&orgId=1&panelId=2&to=now&tz=UTC&width=1000",
		"https://grafana.example.com/grafana/d/abc/latency?viewPanel=panel-7":       "https://grafana.example.com/grafana/render/d-solo/abc/latency?from=now-1h&height=500&panelId=7&to=now&tz=UTC&width=1000",
		"https://evil.example.net/grafana/d/abc/latency?viewPanel=2":                "",
		"https://grafana.example.com/grafana/d/abc/latency":                         "",
		"https://grafana.example.com/grafana/alerting/grafana/abc/view?viewPanel=2": "",
	} {
		if got := renderURL(base, nil, in); got != want {
			t.Errorf("%s:\n got %s\nwant %s", in, got, want)
		}
	}
}

// Grafana links with its root_url; the bridge may reach it at another address. Seen in the rehearsal: root_url
// http://localhost:3000/, GRAFANA_URL http://grafana:3000.
func TestRenderURLOnTheRootURL(t *testing.T) {
	base, _ := url.Parse("http://grafana:3000")
	ext, _ := url.Parse("http://localhost:3000")
	sub, _ := url.Parse("https://ops.example.com/grafana")
	for _, c := range []struct {
		ext      *url.URL
		in, want string
	}{
		{ext, "http://localhost:3000/d/checkout?from=1&orgId=1&to=2&viewPanel=1",
			"http://grafana:3000/render/d-solo/checkout/_?from=now-1h&height=500&orgId=1&panelId=1&to=now&tz=UTC&width=1000"},
		{sub, "https://ops.example.com/grafana/d/abc/latency?viewPanel=2",
			"http://grafana:3000/render/d-solo/abc/latency?from=now-1h&height=500&panelId=2&to=now&tz=UTC&width=1000"},
		{sub, "https://ops.example.com/other/d/abc/latency?viewPanel=2", ""},
		{ext, "https://localhost:3000/d/abc/latency?viewPanel=2", ""},
		{ext, "http://evil.example.net/d/abc/latency?viewPanel=2", ""},
		{nil, "http://localhost:3000/d/abc/latency?viewPanel=2", ""},
	} {
		if got := renderURL(base, c.ext, c.in); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.in, got, c.want)
		}
	}
}

func TestGrafanaImageOnTheRootURLIsFetchedFromGrafana(t *testing.T) {
	var auth []string
	grafana := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.URL.Path+" "+r.Header.Get("Authorization"))
		_, _ = w.Write(pngBytes)
	}))
	defer grafana.Close()
	mk := &Maker{GrafanaURL: grafana.URL, GrafanaToken: "glsa_x", HTTP: grafana.Client()}
	m := grafanaMessage("http://localhost:3000/", "http://localhost:3000/public/img/attachments/a.png",
		"http://localhost:3000/d/abc/disk?viewPanel=2")
	_, ct, err := mk.Picture(context.Background(), m)
	if err != nil || ct != "image/png" || len(auth) != 1 || auth[0] != "/public/img/attachments/a.png Bearer glsa_x" {
		t.Fatalf("image: %v %q %v", err, ct, auth)
	}
	auth = nil
	_, _, err = mk.Picture(context.Background(), grafanaMessage("http://localhost:3000/", "", "http://localhost:3000/d/abc/disk?viewPanel=2"))
	if err != nil || len(auth) != 1 || !strings.HasPrefix(auth[0], "/render/d-solo/abc/disk ") {
		t.Fatalf("render: %v %v", err, auth)
	}
}

func grafanaMessage(base, image, panel string) *payload.Message {
	raw := fmt.Sprintf(`{"groupKey":"k","status":"firing","orgId":1,"externalURL":%q,"alerts":[{"status":"firing",
		"labels":{"alertname":"DiskFull"},"imageURL":%q,"panelURL":%q}]}`, base, image, panel)
	m, err := payload.Parse([]byte(raw))
	if err != nil {
		panic(err)
	}
	return m
}

var pngBytes = func() []byte {
	d, _ := Render(sample())
	return d
}()

func TestGrafanaRenderSendsTheTokenOnlyToGrafana(t *testing.T) {
	var auth []string
	grafana := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		if !strings.HasPrefix(r.URL.Path, "/render/d-solo/abc/") {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(pngBytes)
	}))
	defer grafana.Close()
	storage := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, "storage:"+r.Header.Get("Authorization"))
		_, _ = w.Write(pngBytes)
	}))
	defer storage.Close()
	mk := &Maker{GrafanaURL: grafana.URL, GrafanaToken: "glsa_x", HTTP: storage.Client()}

	_, ct, err := mk.Picture(context.Background(), grafanaMessage(grafana.URL, "", grafana.URL+"/d/abc/disk?viewPanel=2"))
	if err != nil || ct != "image/png" || auth[0] != "Bearer glsa_x" {
		t.Fatalf("render: %v %q %v", err, ct, auth)
	}
	auth = nil
	_, _, err = mk.Picture(context.Background(), grafanaMessage(grafana.URL, storage.URL+"/img.png", ""))
	if err != nil || len(auth) != 1 || auth[0] != "storage:" {
		t.Fatalf("storage: %v %v", err, auth)
	}
}

func TestFetchRefusesWhatIsNotAnImage(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html>login</html>"))
	}))
	defer srv.Close()
	mk := &Maker{HTTP: srv.Client()}
	if _, _, err := mk.Picture(context.Background(), grafanaMessage("https://grafana.local", srv.URL+"/x.png", "")); err == nil {
		t.Fatal("took HTML as a picture")
	}
}

// The payload's externalURL is whatever the sender says: the token goes only to the configured Grafana.
func TestTokenIsNotSentToTheAddressInThePayload(t *testing.T) {
	var auth []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.URL.Path+" "+r.Header.Get("Authorization"))
		_, _ = w.Write(pngBytes)
	}))
	defer other.Close()
	mk := &Maker{GrafanaToken: "glsa_x", HTTP: other.Client()}
	_, _, _ = mk.Picture(context.Background(), grafanaMessage(other.URL, other.URL+"/public/img/a.png", other.URL+"/d/abc/disk?viewPanel=2"))
	_, _, _ = mk.Picture(context.Background(), grafanaMessage(other.URL, "", other.URL+"/d/abc/disk?viewPanel=2"))
	for _, a := range auth {
		if strings.Contains(a, "glsa_x") {
			t.Fatalf("token sent to the payload's address: %v", auth)
		}
	}
}
