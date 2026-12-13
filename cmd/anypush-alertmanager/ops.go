package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/anypush/anypush-alertmanager/internal/bridge"
	"github.com/anypush/anypush-alertmanager/internal/config"
	"github.com/anypush/anypush-alertmanager/internal/payload"
	"github.com/anypush/anypush-alertmanager/internal/store"
)

// local is the bridge's own address as seen from this machine.
func (a *app) local(path string) string {
	host, port, err := net.SplitHostPort(a.cfg.Listen)
	if err != nil {
		return "http://127.0.0.1:9097" + path
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	scheme := "http"
	if a.cfg.Webhook.TLSCert != "" {
		scheme = "https"
	}
	return scheme + "://" + net.JoinHostPort(host, port) + path
}

// running says whether a bridge holds the state directory. When it returns false with no error, this process
// has the state open; an error means neither (the directory cannot be read, say).
func (a *app) running() (bool, error) {
	if err := a.open(); err != nil {
		if errors.Is(err, store.ErrLocked) || strings.Contains(err.Error(), "another anypush-alertmanager") {
			return true, nil
		}
		return false, err
	}
	return false, nil
}

func (a *app) get(ctx context.Context, url string) (int, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("User-Agent", userAgent())
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return res.StatusCode, string(raw), nil
}

// scrape reads one metric value from the running bridge.
func scrape(text, name string) (float64, bool) {
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		line := sc.Text()
		if rest, ok := strings.CutPrefix(line, name+" "); ok {
			v, err := strconv.ParseFloat(strings.TrimSpace(rest), 64)
			return v, err == nil
		}
	}
	return 0, false
}

func (a *app) status(ctx context.Context) error {
	running, err := a.running()
	if err != nil {
		return err
	}
	if running {
		code, body, err := a.get(ctx, a.local("/readyz"))
		if err != nil {
			fmt.Fprintf(a.out, "A bridge is running with %s, but %s does not answer: %v\n", a.cfg.StateDir, a.local("/readyz"), err)
			return nil
		}
		fmt.Fprintf(a.out, "Running. Ready: %s", map[bool]string{true: "yes\n", false: "no, " + body}[code == 200])
		if _, m, err := a.get(ctx, a.local("/metrics")); err == nil {
			if v, ok := scrape(m, "anypush_alertmanager_open_questions"); ok {
				fmt.Fprintf(a.out, "Open questions: %d\n", int(v))
			}
			if v, ok := scrape(m, "anypush_alertmanager_last_webhook_timestamp_seconds"); ok && v > 0 {
				fmt.Fprintf(a.out, "Last webhook: %s ago\n", time.Since(time.Unix(int64(v), 0)).Round(time.Second))
			}
		}
		return nil
	}
	defer a.st.Close()
	g := a.cl.Grant()
	switch {
	case g.Valid():
		fmt.Fprintf(a.out, "Connected to %s as %q. Not running.\n", a.cfg.Anypush.URL, a.cfg.Anypush.Name)
	default:
		fmt.Fprintln(a.out, "Not connected. Run login, or serve (it shows the code).")
	}
	n := 0
	_ = a.st.Groups(func(_ string, raw []byte) error {
		var gr bridge.Group
		if json.Unmarshal(raw, &gr) == nil && gr.Status == "firing" {
			n++
			state := "unanswered"
			switch {
			case gr.Ack != nil:
				state = bridge.KindAck + " by " + gr.Ack.By
			case gr.Agent != nil:
				state = "with the agent"
			}
			title := gr.Key
			if gr.Msg != nil {
				title = gr.Msg.AlertName()
			}
			fmt.Fprintf(a.out, "  %s: %s\n", title, state)
		}
		return nil
	})
	fmt.Fprintf(a.out, "Firing groups: %d. Webhooks waiting: %d.\n", n, a.st.InboxLen())
	return nil
}

type check struct {
	ok   bool
	warn bool
	hop  string
	msg  string
	fix  string
}

func (a *app) doctor(ctx context.Context) (bool, error) {
	var out []check
	add := func(c check) { out = append(out, c) }

	// anypush, and the clock against its answer.
	if req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.Anypush.URL+"/.well-known/oauth-protected-resource/mcp", nil); err == nil {
		req.Header.Set("User-Agent", userAgent())
		res, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
		switch {
		case err != nil:
			add(check{hop: "anypush", msg: a.cfg.Anypush.URL + " does not answer: " + err.Error(),
				fix: "allow outbound HTTPS to " + a.cfg.Anypush.URL + " (a proxy works: HTTPS_PROXY)"})
		case res.StatusCode != 200:
			res.Body.Close()
			add(check{hop: "anypush", msg: fmt.Sprintf("discovery answered HTTP %d", res.StatusCode), fix: "check ANYPUSH_URL"})
		default:
			res.Body.Close()
			if a.cl == nil {
				add(check{ok: true, hop: "anypush", msg: a.cfg.Anypush.URL + " answers"})
			} else if _, err := a.cl.Metadata(ctx); err != nil {
				add(check{hop: "anypush", msg: err.Error(), fix: "check ANYPUSH_URL points at anypush.app"})
			} else {
				add(check{ok: true, hop: "anypush", msg: a.cfg.Anypush.URL + " answers and offers the device login"})
			}
			if d, err := http.ParseTime(res.Header.Get("Date")); err == nil {
				skew := time.Since(d)
				if skew < 0 {
					skew = -skew
				}
				if skew > 30*time.Second {
					add(check{warn: true, hop: "clock", msg: fmt.Sprintf("this machine's clock is %s off", skew.Round(time.Second)),
						fix: "run NTP: silence times and token expiry depend on it"})
				} else {
					add(check{ok: true, hop: "clock", msg: "in step"})
				}
			}
		}
	}

	// The connection, and the bridge itself.
	running, err := a.running()
	if err != nil {
		return true, err
	}
	if running {
		code, body, err := a.get(ctx, a.local("/readyz"))
		switch {
		case err != nil:
			add(check{hop: "bridge", msg: "running, but " + a.local("/readyz") + " does not answer", fix: "check ANYPUSH_LISTEN"})
		case code != 200:
			add(check{hop: "connection", msg: strings.TrimSpace(body), fix: "read the bridge's log for the code, or run login"})
		default:
			add(check{ok: true, hop: "connection", msg: "the running bridge is connected"})
		}
		if _, m, err := a.get(ctx, a.local("/metrics")); err == nil {
			last, _ := scrape(m, "anypush_alertmanager_last_webhook_timestamp_seconds")
			if last == 0 {
				c := check{warn: true, hop: "webhook", msg: "no webhook received yet",
					fix: "add the receiver from init to Alertmanager or Grafana; Alertmanager waits group_wait (30 s) before the first send"}
				if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
					c.fix += ". On Kubernetes, an AlertmanagerConfig only sees alerts from its own namespace unless the Alertmanager's alertmanagerConfigMatcherStrategy is None"
				}
				add(c)
			} else {
				add(check{ok: true, hop: "webhook", msg: fmt.Sprintf("last one %s ago", time.Since(time.Unix(int64(last), 0)).Round(time.Second))})
			}
			if wd, _ := scrape(m, "anypush_alertmanager_last_watchdog_timestamp_seconds"); a.cfg.Watchdog.URL != "" || a.cfg.Watchdog.URLFile != "" {
				switch {
				case wd == 0:
					add(check{warn: true, hop: "watchdog", msg: "no Watchdog alert received yet",
						fix: "route the Watchdog alert to this receiver with group_interval: 1m and repeat_interval: 1m (init prints it)"})
				case time.Since(time.Unix(int64(wd), 0)) > 3*time.Minute:
					add(check{warn: true, hop: "watchdog", msg: fmt.Sprintf("the last Watchdog alert came %s ago", time.Since(time.Unix(int64(wd), 0)).Round(time.Second)),
						fix: "set repeat_interval: 1m on the Watchdog route, well under the channel's expected interval"})
				default:
					add(check{ok: true, hop: "watchdog", msg: "Watchdog alerts arrive"})
				}
			}
		}
	} else {
		g := a.cl.Grant()
		switch {
		case !g.Valid():
			add(check{hop: "connection", msg: "not connected", fix: "run login (or serve, which shows the code)"})
		default:
			if _, err := a.cl.ListTools(ctx); err != nil {
				add(check{hop: "connection", msg: err.Error(), fix: "run logout, then login"})
			} else {
				add(check{ok: true, hop: "connection", msg: "connected"})
			}
		}
		add(check{warn: true, hop: "bridge", msg: "not running", fix: "start it: anypush-alertmanager serve"})
		if info, err := os.Stat(a.cfg.StateDir); err == nil && info.Mode().Perm()&0o077 != 0 {
			add(check{hop: "state", msg: a.cfg.StateDir + " is readable by others", fix: "chmod 700 " + a.cfg.StateDir})
		}
		a.st.Close()
	}

	// The silence APIs.
	if a.cfg.Ack.Mode == bridge.ModeLocal {
		add(check{ok: true, hop: "silences", msg: "ack mode local: acks stay on this bridge"})
	}
	if a.cfg.Ack.Mode != bridge.ModeLocal {
		if a.cfg.Alertmanager.URL != "" {
			api, err := a.apiFor(&bridge.Group{Source: payload.Alertmanager})
			if err == nil {
				err = api.Status(ctx)
			}
			if err != nil {
				add(check{hop: "alertmanager", msg: err.Error(), fix: "check ANYPUSH_ALERTMANAGER_URL (the address up to the port, without /api/v2) and its credentials"})
			} else {
				add(check{ok: true, hop: "alertmanager", msg: a.cfg.Alertmanager.URL + " answers"})
			}
		} else {
			add(check{ok: true, hop: "alertmanager", msg: "the address comes from each webhook's externalURL (set ANYPUSH_ALERTMANAGER_URL when the bridge cannot reach that address)"})
		}
		if a.cfg.Grafana.URL != "" {
			api, err := a.apiFor(&bridge.Group{Source: payload.Grafana})
			if err == nil {
				err = api.Status(ctx)
			}
			if err != nil {
				add(check{hop: "grafana", msg: err.Error(), fix: "check ANYPUSH_GRAFANA_URL and a service account token with the Editor role (ANYPUSH_GRAFANA_TOKEN)"})
			} else {
				add(check{ok: true, hop: "grafana", msg: a.cfg.Grafana.URL + " answers"})
			}
		}
	}
	if a.cfg.Prometheus.URL != "" {
		code, _, err := a.get(ctx, strings.TrimRight(a.cfg.Prometheus.URL, "/")+"/api/v1/status/buildinfo")
		if err != nil || code != 200 {
			add(check{warn: true, hop: "prometheus", msg: fmt.Sprintf("no answer (%v, HTTP %d)", err, code), fix: "check ANYPUSH_PROMETHEUS_URL; alerts go out without a chart until then"})
		} else {
			add(check{ok: true, hop: "prometheus", msg: "answers; alerts carry a chart"})
		}
	}
	if !a.cfg.HasWebhookAuth() {
		add(check{warn: true, hop: "webhook auth", msg: "the webhook takes requests without a token", fix: "run init and use the token it writes"})
	}

	bad := false
	for _, c := range out {
		mark := "ok  "
		switch {
		case !c.ok && !c.warn:
			mark, bad = "FAIL", true
		case c.warn:
			mark = "warn"
		}
		fmt.Fprintf(a.out, "%s  %-13s %s\n", mark, c.hop, c.msg)
		if c.fix != "" && !c.ok {
			fmt.Fprintf(a.out, "      %-13s fix: %s\n", "", c.fix)
		}
	}
	return bad, nil
}

// test sends a sample alert through the running bridge, so the whole path is the real one.
func (a *app) test(ctx context.Context) error {
	if running, err := a.running(); err != nil {
		return err
	} else if !running {
		a.st.Close()
		return errors.New("start the bridge first (serve), then run test")
	}
	now := time.Now().UTC()
	ext := a.cfg.Alertmanager.URL
	if ext == "" {
		ext = "http://alertmanager.example:9093"
	}
	labels := map[string]string{"alertname": "HighLatency", "service": "checkout", "env": "test",
		"severity": "warning", bridge.TestLabel: "true"}
	body := map[string]any{
		"version": "4", "groupKey": fmt.Sprintf(`{}/{%s="true"}:{alertname="HighLatency", time="%d"}`, bridge.TestLabel, now.Unix()),
		"status": "firing", "receiver": "anypush", "externalURL": ext, "truncatedAlerts": 0,
		"groupLabels":  map[string]string{"alertname": "HighLatency", "service": "checkout"},
		"commonLabels": labels,
		"commonAnnotations": map[string]string{
			"summary": "p99 latency of checkout is 2.4 s, above 1 s. This is a test from anypush-alertmanager.",
		},
		"alerts": []map[string]any{{
			"status": "firing", "labels": labels,
			"annotations": map[string]string{"summary": "p99 latency of checkout is 2.4 s, above 1 s."},
			"startsAt":    now.Add(-3 * time.Minute).Format(time.RFC3339), "endsAt": "0001-01-01T00:00:00Z",
			"generatorURL": "", "fingerprint": "",
		}},
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.local("/webhook"), bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent())
	if tok, _ := config.Secret(a.cfg.Webhook.Token, a.cfg.Webhook.TokenFile); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	} else if a.cfg.Webhook.Username != "" {
		p, _ := config.Secret(a.cfg.Webhook.Password, a.cfg.Webhook.PasswordFile)
		req.SetBasicAuth(a.cfg.Webhook.Username, p)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("the bridge did not take the test: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return fmt.Errorf("the bridge answered HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(msg)))
	}
	fmt.Fprintln(a.out, "Sent a test alert, HighLatency checkout. It reaches your phone in a few seconds.")
	fmt.Fprintln(a.out, "Answer it: the bridge makes no silence for a test, and tells you on the phone which one it would make.")
	return nil
}

const amSnippet = `# Alertmanager (alertmanager.yml). Put these routes FIRST under route.routes:
# continue: true lets the routes below keep working as before.
route:
  routes:
    - receiver: anypush
      matchers: ['alertname = "Watchdog"']
      group_wait: 0s
      group_interval: 1m
      repeat_interval: 1m   # the heartbeat: well under the watchdog channel's interval
      continue: true
    - receiver: anypush
      matchers: ['alertname != "Watchdog"']
      group_by: ['alertname', 'service']   # never empty: an Ack silences the whole group
      repeat_interval: 1h   # how often an unanswered question comes back
      continue: true

receivers:
  - name: anypush
    webhook_configs:
      - url: {{.URL}}
        send_resolved: true
        max_alerts: 20
        http_config:
          authorization:
            credentials_file: {{.TokenFile}}   # or credentials: <the token>
`

const grafanaSteps = `# Grafana: Alerting > Contact points > Add contact point
#   Integration: Webhook    URL: {{.URL}}
#   Optional Webhook settings > Authorization Header: Scheme Bearer, Credentials: the token in {{.TokenFile}}
#   Or under HMAC signature: a secret, and the same one for the bridge in ANYPUSH_WEBHOOK_HMAC_SECRET_FILE
# Then point a notification policy at it. For Ack to silence Grafana alerts, give the bridge a service
# account token with the Editor role: ANYPUSH_GRAFANA_URL and ANYPUSH_GRAFANA_TOKEN.
`

func (a *app) initCmd(_ context.Context, printOnly bool) error {
	tokenFile := a.cfg.Webhook.TokenFile
	if tokenFile == "" {
		tokenFile = filepath.Join(a.cfg.StateDir, "webhook-token")
	}
	wrote := false
	if a.cfg.Webhook.Token == "" && !printOnly {
		if _, err := os.Stat(tokenFile); errors.Is(err, os.ErrNotExist) {
			if err := os.MkdirAll(filepath.Dir(tokenFile), 0o700); err != nil {
				return err
			}
			b := make([]byte, 32)
			if _, err := rand.Read(b); err != nil {
				return err
			}
			if err := os.WriteFile(tokenFile, []byte(base64.RawURLEncoding.EncodeToString(b)+"\n"), 0o600); err != nil {
				return err
			}
			wrote = true
		}
	}
	host, port, _ := net.SplitHostPort(a.cfg.Listen)
	if host == "" || host == "0.0.0.0" || host == "::" {
		h, _ := os.Hostname()
		host = h
	}
	scheme := "http"
	if a.cfg.Webhook.TLSCert != "" {
		scheme = "https"
	}
	data := struct{ URL, TokenFile string }{scheme + "://" + net.JoinHostPort(host, port) + "/webhook", tokenFile}
	w := a.out
	if wrote {
		fmt.Fprintf(w, "Wrote a new webhook token to %s (mode 600). Alertmanager reads the same file, or a copy of it.\n\n", tokenFile)
	}
	fmt.Fprintf(w, "# The bridge's settings\nANYPUSH_WEBHOOK_TOKEN_FILE=%s\nANYPUSH_LISTEN=%s\n\n", tokenFile, a.cfg.Listen)
	if !loopback(a.cfg.Listen) && a.cfg.Webhook.TLSCert == "" {
		fmt.Fprintln(w, "# The webhook is plain HTTP: keep it on a private network, or set ANYPUSH_WEBHOOK_TLS_CERT and _KEY.")
		fmt.Fprintln(w)
	}
	if loopback(a.cfg.Listen) {
		fmt.Fprintln(w, "# The bridge listens on this machine only. If Alertmanager runs elsewhere (or in a container),")
		fmt.Fprintln(w, "# set ANYPUSH_LISTEN=0.0.0.0:9097 and use this machine's address below.")
		fmt.Fprintln(w)
	}
	for _, t := range []string{amSnippet, grafanaSteps} {
		if err := template.Must(template.New("").Parse(t)).Execute(w, data); err != nil {
			return err
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintln(w, "# Next: anypush-alertmanager serve   (it shows the code to scan the first time)")
	return nil
}
