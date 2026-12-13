// Package relay talks to anypush: OAuth (client registration, the device authorization grant, refresh) and the
// hosted MCP endpoint, one POST per tool call.
package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Scopes the bridge asks for.
const Scopes = "notify ask"

// Grant is what a login leaves behind. It is a secret: it is kept in the state file and never logged.
type Grant struct {
	ClientID     string    `json:"client_id"`
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	Expiry       time.Time `json:"expiry"`
	Issued       time.Time `json:"issued"`
	Scope        string    `json:"scope"`
}

// Valid says whether the grant can still be used: it has a refresh token.
func (g *Grant) Valid() bool { return g != nil && g.RefreshToken != "" }

// Metadata is the part of the authorization server's metadata (RFC 8414) the bridge needs.
type Metadata struct {
	Issuer                      string   `json:"issuer"`
	RegistrationEndpoint        string   `json:"registration_endpoint"`
	TokenEndpoint               string   `json:"token_endpoint"`
	DeviceAuthorizationEndpoint string   `json:"device_authorization_endpoint"`
	RevocationEndpoint          string   `json:"revocation_endpoint"`
	GrantTypesSupported         []string `json:"grant_types_supported"`
}

// DeviceGrantType is RFC 8628's grant type.
const DeviceGrantType = "urn:ietf:params:oauth:grant-type:device_code"

// DeviceAuth is the device authorization response (RFC 8628 section 3.2).
type DeviceAuth struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

// OAuthError is an error the authorization server answered with.
type OAuthError struct {
	Status      int
	Code        string `json:"error"`
	Description string `json:"error_description"`
}

func (e *OAuthError) Error() string {
	if e.Description != "" {
		return fmt.Sprintf("anypush: %s: %s", e.Code, e.Description)
	}
	return fmt.Sprintf("anypush: %s (HTTP %d)", e.Code, e.Status)
}

// ErrGrantLost means the refresh token no longer works: someone must log in again.
var ErrGrantLost = errors.New("anypush: the connection was revoked or expired; run login again")

// Saver keeps the grant. It must return only once the grant is durable: the refresh token rotates, and the old one
// stops working 30 seconds after the new one was issued.
type Saver func(Grant) error

// Client is an anypush client. Safe for concurrent use.
type Client struct {
	Base      string // https://anypush.app
	MCPURL    string // https://anypush.app/mcp
	UserAgent string
	HTTP      *http.Client // for tool calls that wait up to 50 s
	Save      Saver

	mu       sync.Mutex // guards grant and meta
	grant    Grant
	meta     *Metadata
	refresh  sync.Mutex // one refresh at a time
	lost     bool
	onChange func(valid bool)
	now      func() time.Time
	sleep    func(context.Context, time.Duration) error
}

// New makes a client for base (no trailing slash).
func New(base, userAgent string, save Saver) *Client {
	base = strings.TrimRight(base, "/")
	return &Client{
		Base: base, MCPURL: base + "/mcp", UserAgent: userAgent, Save: save,
		HTTP: &http.Client{Timeout: 90 * time.Second},
		now:  time.Now, sleep: sleepCtx,
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// SetGrant loads a saved grant.
func (c *Client) SetGrant(g Grant) {
	c.mu.Lock()
	c.grant = g
	c.lost = !g.Valid()
	c.mu.Unlock()
}

// Grant returns a copy of the current grant.
func (c *Client) Grant() Grant {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.grant
}

// GrantValid says whether the bridge is connected.
func (c *Client) GrantValid() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.grant.Valid() && !c.lost
}

// OnGrantChange is called when the grant becomes valid or is lost.
func (c *Client) OnGrantChange(f func(valid bool)) { c.onChange = f }

func (c *Client) markLost() {
	c.mu.Lock()
	was := !c.lost
	c.lost = true
	c.mu.Unlock()
	if was && c.onChange != nil {
		c.onChange(false)
	}
}

// Metadata fetches and caches the authorization server's metadata.
func (c *Client) Metadata(ctx context.Context) (*Metadata, error) {
	c.mu.Lock()
	m := c.meta
	c.mu.Unlock()
	if m != nil {
		return m, nil
	}
	// The host's root metadata may belong to another authorization server (anypush.app's is the store's), so
	// follow the MCP resource's own metadata to its authorization server (RFC 9728), then read that server's
	// metadata at the path-inserted address (RFC 8414 section 3.1).
	var res struct {
		AuthorizationServers []string `json:"authorization_servers"`
	}
	if err := c.getJSON(ctx, c.Base+"/.well-known/oauth-protected-resource/mcp", &res); err != nil {
		return nil, fmt.Errorf("anypush: reading the MCP resource metadata: %w", err)
	}
	if len(res.AuthorizationServers) == 0 {
		return nil, errors.New("anypush: the MCP resource names no authorization server")
	}
	issuer := res.AuthorizationServers[0]
	base, err1 := url.Parse(c.Base)
	iss, err2 := url.Parse(issuer)
	if err1 != nil || err2 != nil || iss.Scheme != base.Scheme || iss.Host != base.Host {
		// Tokens go to whatever this names: never follow it off the configured host.
		return nil, fmt.Errorf("anypush: the authorization server %q is not on %s", issuer, c.Base)
	}
	var out Metadata
	if err := c.getJSON(ctx, iss.Scheme+"://"+iss.Host+"/.well-known/oauth-authorization-server"+strings.TrimSuffix(iss.Path, "/"), &out); err != nil {
		return nil, fmt.Errorf("anypush: reading the OAuth metadata: %w", err)
	}
	if out.Issuer != issuer {
		return nil, fmt.Errorf("anypush: the OAuth metadata is for %q, not %q", out.Issuer, issuer)
	}
	if out.TokenEndpoint == "" || out.RegistrationEndpoint == "" {
		return nil, errors.New("anypush: the OAuth metadata has no token or registration endpoint")
	}
	if out.DeviceAuthorizationEndpoint == "" {
		return nil, errors.New("anypush: this server does not offer the device login yet")
	}
	c.mu.Lock()
	c.meta = &out
	c.mu.Unlock()
	return &out, nil
}

func (c *Client) getJSON(ctx context.Context, u string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", c.UserAgent)
	req.Header.Set("Accept", "application/json")
	res, err := c.short().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(v)
}

func (c *Client) short() *http.Client {
	h := *c.HTTP
	h.Timeout = 30 * time.Second
	return &h
}

// Register makes this bridge a client of anypush (RFC 7591), with no secret and no redirect address.
func (c *Client) Register(ctx context.Context, name string) (string, error) {
	m, err := c.Metadata(ctx)
	if err != nil {
		return "", err
	}
	body, _ := json.Marshal(map[string]any{
		"client_name":                name,
		"grant_types":                []string{DeviceGrantType, "refresh_token"},
		"token_endpoint_auth_method": "none",
		"scope":                      Scopes,
		"software_id":                "anypush-alertmanager",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.RegistrationEndpoint, strings.NewReader(string(body)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", c.UserAgent)
	res, err := c.short().Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusCreated {
		return "", oauthErr(res.StatusCode, raw)
	}
	var out struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.ClientID == "" {
		return "", errors.New("anypush: the registration answer has no client_id")
	}
	return out.ClientID, nil
}

func oauthErr(status int, raw []byte) error {
	e := &OAuthError{Status: status}
	_ = json.Unmarshal(raw, e)
	if e.Code == "" {
		e.Code = "http_" + fmt.Sprint(status)
	}
	return e
}

func (c *Client) form(ctx context.Context, endpoint string, v url.Values) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(v.Encode()))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.UserAgent)
	res, err := c.short().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return res.StatusCode, raw, err
}

// StartDevice begins a device login (RFC 8628 section 3.1).
func (c *Client) StartDevice(ctx context.Context, clientID string) (*DeviceAuth, error) {
	m, err := c.Metadata(ctx)
	if err != nil {
		return nil, err
	}
	status, raw, err := c.form(ctx, m.DeviceAuthorizationEndpoint, url.Values{
		"client_id": {clientID}, "scope": {Scopes}, "resource": {c.MCPURL},
	})
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, oauthErr(status, raw)
	}
	var d DeviceAuth
	if err := json.Unmarshal(raw, &d); err != nil || d.DeviceCode == "" || d.UserCode == "" {
		return nil, errors.New("anypush: the device login answer is incomplete")
	}
	if d.Interval <= 0 {
		d.Interval = 5
	}
	if d.ExpiresIn <= 0 {
		d.ExpiresIn = 300
	}
	return &d, nil
}

type tokenAnswer struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
}

// PollDevice waits for the person to approve the login, honoring the interval and slow_down. It saves the grant
// before it returns it.
func (c *Client) PollDevice(ctx context.Context, clientID string, d *DeviceAuth) (Grant, error) {
	m, err := c.Metadata(ctx)
	if err != nil {
		return Grant{}, err
	}
	interval := time.Duration(d.Interval) * time.Second
	deadline := c.now().Add(time.Duration(d.ExpiresIn) * time.Second)
	for {
		if err := c.sleep(ctx, interval); err != nil {
			return Grant{}, err
		}
		if c.now().After(deadline) {
			return Grant{}, &OAuthError{Code: "expired_token", Description: "the code ran out before it was approved"}
		}
		status, raw, err := c.form(ctx, m.TokenEndpoint, url.Values{
			"grant_type": {DeviceGrantType}, "device_code": {d.DeviceCode}, "client_id": {clientID}, "resource": {c.MCPURL},
		})
		if err != nil {
			// A network error: keep polling until the code expires.
			continue
		}
		if status == http.StatusOK {
			return c.adopt(clientID, raw)
		}
		e := oauthErr(status, raw).(*OAuthError)
		switch e.Code {
		case "authorization_pending":
		case "slow_down":
			interval += 5 * time.Second
		default:
			return Grant{}, e
		}
	}
}

// adopt reads a token answer, saves the grant, then makes it current.
func (c *Client) adopt(clientID string, raw []byte) (Grant, error) {
	var t tokenAnswer
	if err := json.Unmarshal(raw, &t); err != nil || t.AccessToken == "" || t.RefreshToken == "" {
		return Grant{}, errors.New("anypush: the token answer is incomplete")
	}
	now := c.now()
	if t.ExpiresIn <= 0 {
		t.ExpiresIn = 900
	}
	g := Grant{ClientID: clientID, AccessToken: t.AccessToken, RefreshToken: t.RefreshToken,
		Expiry: now.Add(time.Duration(t.ExpiresIn) * time.Second), Issued: now, Scope: t.Scope}
	if c.Save != nil {
		if err := c.Save(g); err != nil {
			return Grant{}, fmt.Errorf("saving the connection: %w", err)
		}
	}
	c.mu.Lock()
	wasLost := c.lost
	c.grant = g
	c.lost = false
	c.mu.Unlock()
	if wasLost && c.onChange != nil {
		c.onChange(true)
	}
	return g, nil
}

// token returns an access token, refreshing it at two thirds of its lifetime.
func (c *Client) token(ctx context.Context) (string, error) {
	g := c.Grant()
	if !g.Valid() || !c.GrantValid() {
		return "", ErrGrantLost
	}
	life := g.Expiry.Sub(g.Issued)
	if c.now().Before(g.Issued.Add(life*2/3)) && g.AccessToken != "" {
		return g.AccessToken, nil
	}
	if err := c.Refresh(ctx, g.RefreshToken); err != nil {
		// A token that is still good is used while a refresh fails for a passing reason.
		if !errors.Is(err, ErrGrantLost) && c.now().Before(g.Expiry.Add(-30*time.Second)) {
			return g.AccessToken, nil
		}
		return "", err
	}
	return c.Grant().AccessToken, nil
}

// Refresh exchanges the refresh token. used is the refresh token the caller saw; when another goroutine already
// rotated it, nothing is done. An answer lost on the way is retried with the same token inside the server's
// 30-second grace (1, 2, 4, 8 s); a refusal means the grant is lost.
func (c *Client) Refresh(ctx context.Context, used string) error {
	c.refresh.Lock()
	defer c.refresh.Unlock()
	g := c.Grant()
	if g.RefreshToken != used {
		return nil
	}
	// A refresh runs to its end even when the caller gives up: the server may already have rotated the token, and
	// only the retries below, inside its 30 s grace, can still collect the new one.
	ctx = context.WithoutCancel(ctx)
	m, err := c.Metadata(ctx)
	if err != nil {
		return err
	}
	backoff := time.Second
	var last error
	for attempt := 0; attempt < 5; attempt++ {
		// 5 s an attempt, so four attempts and their waits fit in the grace (0-5, 6-11, 13-18, 22-27 s).
		actx, cancel := context.WithTimeout(ctx, 5*time.Second)
		status, raw, err := c.form(actx, m.TokenEndpoint, url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {g.RefreshToken}, "client_id": {g.ClientID}, "resource": {c.MCPURL},
		})
		cancel()
		switch {
		case err == nil && status == http.StatusOK:
			_, err := c.adopt(g.ClientID, raw)
			return err
		case err == nil && (status == http.StatusBadRequest || status == http.StatusUnauthorized):
			e := oauthErr(status, raw).(*OAuthError)
			if e.Code == "invalid_grant" || e.Code == "invalid_client" || e.Code == "unauthorized_client" {
				c.markLost()
				return ErrGrantLost
			}
			last = e
		case err == nil:
			last = oauthErr(status, raw)
		default:
			last = err
		}
		if attempt == 4 {
			break
		}
		if err := c.sleep(ctx, backoff); err != nil {
			return err
		}
		backoff *= 2
	}
	return fmt.Errorf("anypush: refreshing the connection: %w", last)
}

// Revoke ends the grant on the server (logout).
func (c *Client) Revoke(ctx context.Context) error {
	g := c.Grant()
	if !g.Valid() {
		return nil
	}
	m, err := c.Metadata(ctx)
	if err != nil {
		return err
	}
	if m.RevocationEndpoint == "" {
		return errors.New("anypush: the server offers no revocation endpoint")
	}
	status, raw, err := c.form(ctx, m.RevocationEndpoint, url.Values{
		"token": {g.RefreshToken}, "token_type_hint": {"refresh_token"}, "client_id": {g.ClientID},
	})
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return oauthErr(status, raw)
	}
	c.markLost()
	return nil
}
