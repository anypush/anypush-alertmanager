package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/mdp/qrterminal/v3"

	"github.com/anypush/anypush-alertmanager/internal/bridge"
	"github.com/anypush/anypush-alertmanager/internal/config"
	"github.com/anypush/anypush-alertmanager/internal/metrics"
	"github.com/anypush/anypush-alertmanager/internal/payload"
	"github.com/anypush/anypush-alertmanager/internal/picture"
	"github.com/anypush/anypush-alertmanager/internal/relay"
	"github.com/anypush/anypush-alertmanager/internal/server"
	"github.com/anypush/anypush-alertmanager/internal/silence"
	"github.com/anypush/anypush-alertmanager/internal/store"
)

type app struct {
	cfg  *config.Config
	log  *slog.Logger
	out  io.Writer // what a person reads: codes, snippets
	errw io.Writer // the log stream; a container shows it first

	st *store.Store
	cl *relay.Client

	apiMu sync.Mutex
	apis  map[string]*silence.API
}

const metaGrant = "grant"

// fallbackName is the client name used when anypush refuses the configured one: the sender alone, which still
// names the product whose logo the app shows.
func (a *app) fallbackName() string {
	if a.cfg.Grafana.URL != "" {
		return "Grafana"
	}
	return "Alertmanager"
}

// open opens the state and the anypush client with the saved connection.
func (a *app) open() error {
	if a.st != nil {
		return nil
	}
	st, err := store.Open(a.cfg.StateDir)
	if err != nil {
		if errors.Is(err, store.ErrLocked) {
			return fmt.Errorf("another anypush-alertmanager uses %s; stop it first, or give this one its own ANYPUSH_STATE_DIR", a.cfg.StateDir)
		}
		return err
	}
	a.st = st
	a.cl = relay.New(a.cfg.Anypush.URL, userAgent(), func(g relay.Grant) error { return st.PutMeta(metaGrant, g) })
	var g relay.Grant
	if found, err := st.GetMeta(metaGrant, &g); err != nil {
		return err
	} else if found {
		a.cl.SetGrant(g)
	}
	return nil
}

// login connects the bridge to anypush. With again it starts a new code when one runs out or is declined.
func (a *app) login(ctx context.Context, again bool) error {
	for {
		clientID := a.cl.Grant().ClientID
		if clientID == "" {
			id, err := a.cl.Register(ctx, a.cfg.Anypush.Name)
			var re *relay.OAuthError
			if errors.As(err, &re) && re.Code == "invalid_client_metadata" && a.cfg.Anypush.Name != a.fallbackName() {
				// anypush refuses names that could pass for its own (a host called "admin-1", say).
				a.log.Warn("anypush refused the name; using "+a.fallbackName(), "name", a.cfg.Anypush.Name, "err", err)
				id, err = a.cl.Register(ctx, a.fallbackName())
			}
			if err != nil {
				return fmt.Errorf("registering with %s: %w", a.cfg.Anypush.URL, err)
			}
			clientID = id
			// Keep the client id now, so a new login reuses the agent channel in the app.
			if err := a.st.PutMeta(metaGrant, relay.Grant{ClientID: id}); err != nil {
				return err
			}
			a.cl.SetGrant(relay.Grant{ClientID: id})
		}
		d, err := a.cl.StartDevice(ctx, clientID)
		var oe *relay.OAuthError
		if errors.As(err, &oe) && (oe.Code == "invalid_client" || oe.Code == "unauthorized_client") {
			a.log.Warn("anypush no longer knows this bridge; registering it again")
			a.cl.SetGrant(relay.Grant{})
			continue
		}
		if err != nil {
			if !again || ctx.Err() != nil {
				return err
			}
			a.log.Warn("could not start a login; trying again in 30 s", "err", err)
			if sleep(ctx, 30*time.Second) != nil {
				return ctx.Err()
			}
			continue
		}
		a.showCode(d)
		_, err = a.cl.PollDevice(ctx, clientID, d)
		if err == nil {
			a.log.Info("connected to anypush", "name", a.cfg.Anypush.Name)
			a.connected(ctx)
			return nil
		}
		if errors.As(err, &oe) && again && (oe.Code == "expired_token" || oe.Code == "access_denied") {
			if oe.Code == "access_denied" {
				a.log.Warn("the login was declined in the app; a new code follows in 30 s")
				if sleep(ctx, 30*time.Second) != nil {
					return ctx.Err()
				}
			} else {
				a.log.Info("the code ran out; here is a new one")
			}
			continue
		}
		return err
	}
}

// showCode prints the code for a person: a QR to scan with the phone, or the address and the code to type.
func (a *app) showCode(d *relay.DeviceAuth) {
	w := a.errw
	var b bytes.Buffer
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "Connect this bridge to anypush. Scan the code with your phone; the anypush app opens:")
	fmt.Fprintln(&b)
	link := d.VerificationURIComplete
	if link == "" {
		link = d.VerificationURI
	}
	qrterminal.GenerateWithConfig(link, qrterminal.Config{Level: qrterminal.L, Writer: &b, HalfBlocks: true,
		BlackChar: qrterminal.BLACK_BLACK, WhiteBlackChar: qrterminal.WHITE_BLACK, WhiteChar: qrterminal.WHITE_WHITE,
		BlackWhiteChar: qrterminal.BLACK_WHITE, QuietZone: 2})
	fmt.Fprintln(&b)
	fmt.Fprintf(&b, "Or open %s on your phone and enter the code %s\n", d.VerificationURI, d.UserCode)
	fmt.Fprintf(&b, "The code works for %d minutes. Approve it in the app and this bridge is connected.\n", max(1, (d.ExpiresIn+30)/60))
	fmt.Fprintln(&b)
	_, _ = w.Write(b.Bytes())
}

// connected tells the phone. Anyone who can read the log could approve the code with their own account: a missing
// push tells the real owner.
func (a *app) connected(ctx context.Context) {
	_, err := a.cl.SendNotify(ctx, relay.Notify{
		Title:   "Connected: " + a.cfg.Anypush.Name,
		Message: "Alerts from this bridge come here. Answer Ack to silence an alert while you work on it.",
	}, relay.Features{})
	if err != nil {
		a.log.Warn("the connected message did not go out", "err", err)
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (a *app) loginCmd(ctx context.Context) error {
	if err := a.open(); err != nil {
		return err
	}
	defer a.st.Close()
	if a.cl.GrantValid() {
		fmt.Fprintln(a.out, "Already connected. Run logout first to connect again.")
		return nil
	}
	a.errw = a.out
	return a.login(ctx, false)
}

func (a *app) logout(ctx context.Context) error {
	if err := a.open(); err != nil {
		return err
	}
	defer a.st.Close()
	if !a.cl.GrantValid() {
		fmt.Fprintln(a.out, "Not connected.")
		return nil
	}
	if err := a.cl.Revoke(ctx); err != nil {
		return fmt.Errorf("revoking: %w", err)
	}
	if err := a.st.PutMeta(metaGrant, relay.Grant{ClientID: a.cl.Grant().ClientID}); err != nil {
		return err
	}
	fmt.Fprintln(a.out, "Logged out. The agent stays in the app until you remove it there.")
	return nil
}

// bridgeConfig turns the settings into the bridge's.
func (a *app) bridgeConfig() (bridge.Config, error) {
	c := a.cfg
	host := config.HostOfName(c.Anypush.Name)
	bc := bridge.Config{Host: host, Choices: c.Choices, AckMode: c.Ack.Mode, AckSlice: time.Duration(c.Ack.Slice),
		AckMax: time.Duration(c.Ack.Max), Expires: time.Duration(c.Expires), StormCap: c.StormCap,
		RingCritical: *c.RingCritical, Watchdog: c.Watchdog.Alertname, Profiles: c.Profiles,
		FollowupLimit: c.Agent.FollowupLimit, FollowupSens: *c.Agent.FollowupSensitive}
	gtoken, err := config.Secret(c.Grafana.Token, c.Grafana.TokenFile)
	if err != nil {
		return bc, fmt.Errorf("grafana token: %w", err)
	}
	mk := &picture.Maker{GrafanaURL: c.Grafana.URL, GrafanaToken: gtoken, UserAgent: userAgent(),
		HTTP: &http.Client{Timeout: 15 * time.Second}}
	if c.Prometheus.URL != "" {
		mk.Prometheus = &picture.Prometheus{URL: c.Prometheus.URL, UserAgent: userAgent(), HTTP: &http.Client{Timeout: 10 * time.Second}}
	}
	bc.Pictures = mk
	switch {
	case c.Agent.URL != "":
		secret, err := config.Secret(c.Agent.Secret, c.Agent.SecretFile)
		if err != nil {
			return bc, fmt.Errorf("agent secret: %w", err)
		}
		bc.Hook = &bridge.WebhookHook{URL: c.Agent.URL, Secret: bridge.ReadSecret(secret), UserAgent: userAgent(),
			HTTP: &http.Client{Timeout: agentTimeout(c)}}
	case len(c.Agent.Command) > 0:
		h, err := bridge.NewCommandHook(c.Agent.Command, agentTimeout(c))
		if err != nil {
			return bc, err
		}
		h.Env = c.Agent.Env
		bc.Hook = h
	}
	return bc, nil
}

// apiFor is the silence API for a group: the configured one, else the one the webhook names in externalURL.
func (a *app) apiFor(g *bridge.Group) (bridge.SilenceAPI, error) {
	c := a.cfg
	var base, token, user, pass string
	grafana := g.Source == payload.Grafana
	if grafana {
		base = c.Grafana.URL
		t, err := config.Secret(c.Grafana.Token, c.Grafana.TokenFile)
		if err != nil {
			return nil, err
		}
		if t == "" {
			return nil, errors.New("no Grafana service account token is set (ANYPUSH_GRAFANA_TOKEN)")
		}
		token = t
	} else {
		base = c.Alertmanager.URL
		user = c.Alertmanager.Username
		p, err := config.Secret(c.Alertmanager.Password, c.Alertmanager.PasswordFile)
		if err != nil {
			return nil, err
		}
		pass = p
	}
	if base == "" && g.Msg != nil {
		if token != "" || user != "" || pass != "" {
			// A webhook may name any host: credentials go only to the configured address.
			return nil, errors.New("credentials are set but no address for them; set ANYPUSH_GRAFANA_URL or ANYPUSH_ALERTMANAGER_URL")
		}
		base = g.Msg.ExternalURL
	}
	if base == "" {
		return nil, errors.New("the webhook names no externalURL; set ANYPUSH_ALERTMANAGER_URL")
	}
	key := string(g.Source) + " " + base
	a.apiMu.Lock()
	defer a.apiMu.Unlock()
	if api, ok := a.apis[key]; ok {
		return api, nil
	}
	var api *silence.API
	if grafana {
		api = silence.ForGrafana(base, token)
	} else {
		api = silence.ForAlertmanager(base)
		api.User, api.Pass = user, pass
	}
	api.UserAgent = userAgent()
	if a.apis == nil {
		a.apis = map[string]*silence.API{}
	}
	a.apis[key] = api
	return api, nil
}

// watchdog returns the heartbeat and the lost-connection message for the watchdog channel, nil without one.
func (a *app) watchdog() (beat, lost func(ctx context.Context) error, err error) {
	addr, err := config.Secret(a.cfg.Watchdog.URL, a.cfg.Watchdog.URLFile)
	if err != nil || addr == "" {
		return nil, nil, err
	}
	addr = strings.TrimRight(addr, "/")
	client := &http.Client{Timeout: 15 * time.Second}
	post := func(ctx context.Context, url string, body []byte) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("User-Agent", userAgent())
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := client.Do(req)
		if err != nil {
			// The address is a secret: never let it into the log.
			return errors.New("the watchdog channel did not answer")
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
		res.Body.Close()
		if res.StatusCode/100 != 2 {
			return fmt.Errorf("the watchdog channel answered HTTP %d", res.StatusCode)
		}
		return nil
	}
	beat = func(ctx context.Context) error { return post(ctx, addr+"/0", nil) }
	lost = func(ctx context.Context) error {
		body, _ := json.Marshal(map[string]string{
			"title":    "Alertmanager bridge disconnected",
			"message":  fmt.Sprintf("%s lost its anypush connection, so alerts no longer reach you. Run login again (or read its log for the code).", a.cfg.Anypush.Name),
			"priority": "high",
		})
		return post(ctx, addr, body)
	}
	return beat, lost, nil
}

func (a *app) serve(ctx context.Context) error {
	if err := a.open(); err != nil {
		return err
	}
	defer a.st.Close()
	bc, err := a.bridgeConfig()
	if err != nil {
		return err
	}
	beat, lost, err := a.watchdog()
	if err != nil {
		return fmt.Errorf("watchdog address: %w", err)
	}
	reg := metrics.New()
	m := bridge.NewMetrics(reg)
	m.GrantValid.Set(0) // until a login or a saved grant proves otherwise, so the "disconnected" rule can fire
	reg.Gauge("anypush_alertmanager_build_info", "The running version.", "version").Set(1, version)
	reg.GaugeFunc("anypush_alertmanager_inbox_length", "Webhooks kept and not yet worked.", func() float64 { return float64(a.st.InboxLen()) })
	b := bridge.New(bc, bridge.Options{Store: a.st, Relay: a.cl, APIFor: a.apiFor, Log: a.log, Metrics: m, Beat: beat, LostSay: lost})

	token, err := config.Secret(a.cfg.Webhook.Token, a.cfg.Webhook.TokenFile)
	if err != nil {
		return fmt.Errorf("webhook token: %w", err)
	}
	pass, err := config.Secret(a.cfg.Webhook.Password, a.cfg.Webhook.PasswordFile)
	if err != nil {
		return fmt.Errorf("webhook password: %w", err)
	}
	hmacKey, err := config.Secret(a.cfg.Webhook.HMACSecret, a.cfg.Webhook.HMACFile)
	if err != nil {
		return fmt.Errorf("webhook HMAC secret: %w", err)
	}
	if token == "" && a.cfg.Webhook.Username == "" && hmacKey == "" && !loopback(a.cfg.Listen) {
		return errors.New("the webhook listens beyond this machine with no token: set ANYPUSH_WEBHOOK_TOKEN (init makes one)")
	}
	srv := &server.Server{Recv: b, Token: token, Username: a.cfg.Webhook.Username, Password: pass, Metrics: reg,
		HMACKey: hmacKey, HMACHeader: a.cfg.Webhook.HMACHeader, HMACTimestampHeader: a.cfg.Webhook.HMACTimestampHeader,
		Requests: m.Webhooks, Last: m.LastWebhook, Log: a.log, Now: time.Now,
		Ready: func() (bool, string) {
			if !a.cl.GrantValid() {
				return false, "not connected to anypush: scan the code in the log, or run login"
			}
			return true, ""
		}}
	ln, err := net.Listen("tcp", a.cfg.Listen)
	if err != nil {
		return err
	}
	hs := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute}
	go func() {
		var err error
		if a.cfg.Webhook.TLSCert != "" {
			err = hs.ServeTLS(ln, a.cfg.Webhook.TLSCert, a.cfg.Webhook.TLSKey)
		} else {
			err = hs.Serve(ln)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			a.log.Error("the webhook server stopped", "err", err)
		}
	}()
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
	}()
	a.log.Info("listening", "address", ln.Addr().String(), "version", version, "state", a.cfg.StateDir)

	lostCh := make(chan struct{}, 1)
	a.cl.OnGrantChange(func(valid bool) {
		if valid {
			m.GrantValid.Set(1)
			return
		}
		m.GrantValid.Set(0)
		// Forget the dead refresh token, so a restart does not try it again; keep the client id.
		_ = a.st.PutMeta(metaGrant, relay.Grant{ClientID: a.cl.Grant().ClientID})
		go b.GrantLost(context.WithoutCancel(ctx))
		select {
		case lostCh <- struct{}{}:
		default:
		}
	})
	if !a.cl.GrantValid() {
		if err := a.loginUntil(ctx); err != nil {
			return nil
		}
	}
	m.GrantValid.Set(1)
	if f, err := a.cl.ListTools(ctx); err == nil {
		b.SetFeatures(f)
	} else {
		a.log.Warn("could not read the tool list; sending without idempotency keys", "err", err)
	}
	a.resolveMode(ctx, b)

	bctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go b.Run(bctx)
	// A lost connection shows a new code in the log, so whoever watches it can connect again.
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-lostCh:
			a.log.Error("the anypush connection is lost; scan the new code to connect again")
			if err := a.loginUntil(ctx); err != nil {
				return nil
			}
		}
	}
}

// loginUntil logs in, and on failure tries again with a growing pause, until it works or ctx ends. Meanwhile the
// webhook keeps taking alerts into the inbox, so nothing is lost while nobody is connected; exiting instead would
// make a container restart in a tight loop.
func (a *app) loginUntil(ctx context.Context) error {
	pause := 5 * time.Second
	for {
		err := a.login(ctx, true)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		a.log.Error("could not connect to anypush; trying again", "err", err, "in", pause.String())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pause):
		}
		pause = min(pause*2, 5*time.Minute)
	}
}

// resolveMode decides auto: silences. It probes the configured APIs only to say early when one does not
// answer; it does not give up on them, because an API that is restarting with the bridge answers a minute
// later. Each Ack tries its silence and falls back to a local ack for that group when it fails. With no API
// configured the bridge uses the address each webhook names.
func (a *app) resolveMode(ctx context.Context, b *bridge.Bridge) {
	if a.cfg.Ack.Mode != bridge.ModeAuto {
		b.SetMode(a.cfg.Ack.Mode)
		return
	}
	var probes []*bridge.Group
	if a.cfg.Alertmanager.URL != "" {
		probes = append(probes, &bridge.Group{Source: payload.Alertmanager})
	}
	if a.cfg.Grafana.URL != "" {
		probes = append(probes, &bridge.Group{Source: payload.Grafana})
	}
	for _, g := range probes {
		api, err := a.apiFor(g)
		if err == nil {
			cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err = api.Status(cctx)
			cancel()
		}
		if err != nil {
			a.log.Warn("the silence API does not answer now; an Ack that still cannot make its silence stops only the questions",
				"source", g.Source, "err", err)
		}
	}
	b.SetMode(bridge.ModeSilence)
}

func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// agentTimeout is the configured hook timeout, 10 minutes when none is set (config allows at most 15).
func agentTimeout(c *config.Config) time.Duration {
	if t := time.Duration(c.Agent.Timeout); t > 0 {
		return t
	}
	return 10 * time.Minute
}
