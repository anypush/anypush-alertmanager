package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAnypush is the platform's OAuth server and MCP endpoint, as far as the bridge uses them.
type fakeAnypush struct {
	mu        sync.Mutex
	srv       *httptest.Server
	pending   int  // device polls answered authorization_pending before approval
	slowDown  bool // answer slow_down once
	n         int
	refresh   string            // the current refresh token
	prev      string            // the previous one, honored inside the grace window
	graceLeft int               // refreshes with prev still answered
	dropNext  bool              // the next refresh succeeds on the server, but its answer is lost
	access    map[string]bool   // valid access tokens
	calls     []map[string]any  // tool calls
	toolText  string            // when set, tools/call answers isError with this text
	refuseMCP bool              // the MCP endpoint answers 401 to every token
	forms     []tokForm         // token endpoint requests
	tokens    map[string]string // access token -> refresh token at issue
}

type tokForm struct{ grant, refresh string }

func newFake(t *testing.T) *fakeAnypush {
	f := &fakeAnypush{access: map[string]bool{}, tokens: map[string]string{}}
	mux := http.NewServeMux()
	// Like anypush.app: the root metadata belongs to another server; the MCP resource points at /h/oauth.
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		b := f.srv.URL
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": b, "token_endpoint": b + "/shop/token"})
	})
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"resource": f.srv.URL + "/mcp",
			"authorization_servers": []string{f.srv.URL + "/h/oauth"}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server/h/oauth", func(w http.ResponseWriter, r *http.Request) {
		b := f.srv.URL
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": b + "/h/oauth", "token_endpoint": b + "/h/oauth/token",
			"registration_endpoint": b + "/h/oauth/register", "device_authorization_endpoint": b + "/h/oauth/device_authorization",
			"revocation_endpoint": b + "/h/oauth/revoke"})
	})
	mux.HandleFunc("/h/oauth/register", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["token_endpoint_auth_method"] != "none" {
			http.Error(w, `{"error":"invalid_client_metadata"}`, 400)
			return
		}
		w.WriteHeader(201)
		_, _ = w.Write([]byte(`{"client_id":"client-1"}`))
	})
	mux.HandleFunc("/h/oauth/device_authorization", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("client_id") != "client-1" {
			http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"device_code":"dc","user_code":"ABCD-EFGH","verification_uri":"https://x/h/oauth/connect",
			"verification_uri_complete":"https://x/h/oauth/connect?code=ABCD-EFGH","expires_in":300,"interval":5}`))
	})
	mux.HandleFunc("/h/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		f.forms = append(f.forms, tokForm{r.Form.Get("grant_type"), r.Form.Get("refresh_token")})
		w.Header().Set("Content-Type", "application/json")
		switch r.Form.Get("grant_type") {
		case DeviceGrantType:
			if f.slowDown {
				f.slowDown = false
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"slow_down"}`))
				return
			}
			if f.pending > 0 {
				f.pending--
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
				return
			}
			f.issue(w)
		case "refresh_token":
			rt := r.Form.Get("refresh_token")
			switch {
			case rt == f.refresh:
			case rt == f.prev && f.graceLeft > 0:
				f.graceLeft--
			default:
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
				return
			}
			if f.dropNext {
				f.dropNext = false
				f.prev, f.graceLeft = f.refresh, 3
				f.n++
				f.refresh = fmt.Sprintf("rt-%d", f.n)
				// The server rotated; the client never hears of it.
				hj, _ := w.(http.Hijacker)
				c, _, _ := hj.Hijack()
				_ = c.Close()
				return
			}
			f.issue(w)
		}
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		f.mu.Lock()
		ok := f.access[tok] && !f.refuseMCP
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(401)
			return
		}
		if r.Header.Get("MCP-Protocol-Version") == "" || r.Header.Get("Mcp-Method") != "tools/call" {
			http.Error(w, "missing MCP headers", 400)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		f.mu.Lock()
		f.calls = append(f.calls, req)
		text := f.toolText
		f.mu.Unlock()
		if text != "" {
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":%q}]}}`, text)
			return
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{}"}],"structuredContent":{"id":7,"status":"waiting"}}}`))
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// issue answers new tokens; the caller holds f.mu.
func (f *fakeAnypush) issue(w http.ResponseWriter) {
	if f.refresh != "" {
		f.prev, f.graceLeft = f.refresh, 0
	}
	f.n++
	f.refresh = fmt.Sprintf("rt-%d", f.n)
	at := fmt.Sprintf("at-%d", f.n)
	f.access[at] = true
	_, _ = fmt.Fprintf(w, `{"access_token":%q,"refresh_token":%q,"expires_in":900,"token_type":"Bearer","scope":"notify ask"}`, at, f.refresh)
}

type fakeTime struct {
	mu     sync.Mutex
	t      time.Time
	sleeps []time.Duration
}

func (ft *fakeTime) now() time.Time { ft.mu.Lock(); defer ft.mu.Unlock(); return ft.t }
func (ft *fakeTime) sleep(_ context.Context, d time.Duration) error {
	ft.mu.Lock()
	ft.t = ft.t.Add(d)
	ft.sleeps = append(ft.sleeps, d)
	ft.mu.Unlock()
	return nil
}

func client(t *testing.T, f *fakeAnypush) (*Client, *fakeTime, *[]Grant) {
	var saved []Grant
	c := New(f.srv.URL, "anypush-alertmanager/test", func(g Grant) error { saved = append(saved, g); return nil })
	ft := &fakeTime{t: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)}
	c.now, c.sleep = ft.now, ft.sleep
	return c, ft, &saved
}

func login(t *testing.T, c *Client) Grant {
	t.Helper()
	ctx := context.Background()
	id, err := c.Register(ctx, "Alertmanager (test)")
	if err != nil {
		t.Fatal(err)
	}
	d, err := c.StartDevice(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	g, err := c.PollDevice(ctx, id, d)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestDeviceLoginHonorsPendingAndSlowDownAndSavesFirst(t *testing.T) {
	f := newFake(t)
	f.pending, f.slowDown = 2, true
	c, ft, saved := client(t, f)
	g := login(t, c)
	if g.ClientID != "client-1" || g.RefreshToken != "rt-1" || !c.GrantValid() {
		t.Fatalf("grant %+v", g)
	}
	if len(*saved) != 1 || (*saved)[0].RefreshToken != "rt-1" {
		t.Fatalf("saved %+v", *saved)
	}
	// 5 s, then slow_down adds 5 s for every poll after it.
	want := []time.Duration{5 * time.Second, 10 * time.Second, 10 * time.Second, 10 * time.Second}
	if fmt.Sprint(ft.sleeps) != fmt.Sprint(want) {
		t.Fatalf("intervals %v want %v", ft.sleeps, want)
	}
}

func TestDeviceCodeRunsOut(t *testing.T) {
	f := newFake(t)
	f.pending = 1000
	c, _, _ := client(t, f)
	_, err := func() (Grant, error) {
		id, _ := c.Register(context.Background(), "x")
		d, _ := c.StartDevice(context.Background(), id)
		return c.PollDevice(context.Background(), id, d)
	}()
	var oe *OAuthError
	if !errors.As(err, &oe) || oe.Code != "expired_token" {
		t.Fatalf("err %v", err)
	}
}

func TestRefreshAtTwoThirdsAndCallCarriesTheToken(t *testing.T) {
	f := newFake(t)
	c, ft, saved := client(t, f)
	login(t, c)
	if _, err := c.SendNotify(context.Background(), Notify{Message: "hi"}, Features{}); err != nil {
		t.Fatal(err)
	}
	if len(f.forms) != 1 {
		t.Fatalf("refreshed too early: %v", f.forms)
	}
	ft.t = ft.t.Add(601 * time.Second) // past two thirds of 900 s
	if _, err := c.SendNotify(context.Background(), Notify{Message: "hi", IdempotencyKey: "am-1"}, Features{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SendNotify(context.Background(), Notify{Message: "hi", IdempotencyKey: "am-2"}, Features{IdempotencyKey: true}); err != nil {
		t.Fatal(err)
	}
	if len(f.forms) != 2 || f.forms[1].grant != "refresh_token" || f.forms[1].refresh != "rt-1" {
		t.Fatalf("forms %v", f.forms)
	}
	if last := (*saved)[len(*saved)-1]; last.RefreshToken != "rt-2" {
		t.Fatalf("new refresh token not saved: %+v", last)
	}
	args := f.calls[1]["params"].(map[string]any)["arguments"].(map[string]any)
	if _, has := args["idempotency_key"]; has {
		t.Fatal("idempotency_key sent to a server that does not offer it")
	}
	args = f.calls[2]["params"].(map[string]any)["arguments"].(map[string]any)
	if args["idempotency_key"] != "am-2" {
		t.Fatalf("idempotency_key missing: %v", args)
	}
}

func TestLostRefreshAnswerIsRetriedWithTheSameToken(t *testing.T) {
	f := newFake(t)
	c, ft, _ := client(t, f)
	login(t, c)
	f.dropNext = true
	if err := c.Refresh(context.Background(), "rt-1"); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if c.Grant().RefreshToken != "rt-3" || !c.GrantValid() {
		t.Fatalf("grant %+v", c.Grant())
	}
	if len(ft.sleeps) == 0 || ft.sleeps[len(ft.sleeps)-1] != time.Second {
		t.Fatalf("no 1 s retry: %v", ft.sleeps)
	}
	for _, fm := range f.forms[1:] {
		if fm.refresh != "rt-1" {
			t.Fatalf("retried with another token: %v", f.forms)
		}
	}
}

func TestRefusedRefreshLosesTheGrantAndSaysSo(t *testing.T) {
	f := newFake(t)
	c, _, _ := client(t, f)
	login(t, c)
	var changes []bool
	c.OnGrantChange(func(v bool) { changes = append(changes, v) })
	f.mu.Lock()
	f.refresh, f.prev = "rotated-elsewhere", ""
	f.mu.Unlock()
	if err := c.Refresh(context.Background(), "rt-1"); !errors.Is(err, ErrGrantLost) {
		t.Fatalf("err %v", err)
	}
	if c.GrantValid() || fmt.Sprint(changes) != "[false]" {
		t.Fatalf("valid %v changes %v", c.GrantValid(), changes)
	}
	if _, err := c.SendNotify(context.Background(), Notify{Message: "x"}, Features{}); !errors.Is(err, ErrGrantLost) {
		t.Fatalf("call after loss: %v", err)
	}
}

func TestToolErrorsSplitIntoRetryAndRefusal(t *testing.T) {
	f := newFake(t)
	c, _, _ := client(t, f)
	login(t, c)
	f.toolText = "Too many questions. Try again in 12 seconds."
	_, err := c.SendAsk(context.Background(), Ask{Question: "q"}, Features{})
	var re *RetryError
	if !errors.As(err, &re) || re.Wait != 12*time.Second {
		t.Fatalf("err %#v", err)
	}
	f.toolText = "choices: at most 8"
	_, err = c.SendAsk(context.Background(), Ask{Question: "q"}, Features{})
	var te *ToolError
	if !errors.As(err, &te) || errors.As(err, &re) {
		t.Fatalf("err %#v", err)
	}
}

func TestMetadataNeverFollowsAnotherHost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/oauth-protected-resource/mcp" {
			_, _ = w.Write([]byte(`{"authorization_servers":["https://evil.example/h/oauth"]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	c := New(srv.URL, "test", func(Grant) error { return nil })
	if _, err := c.Metadata(t.Context()); err == nil || !strings.Contains(err.Error(), "is not on") {
		t.Fatalf("err = %v, want a refusal", err)
	}
}

func TestRepeated401KeepsTheGrant(t *testing.T) {
	f := newFake(t)
	c, _, _ := client(t, f)
	login(t, c)
	f.mu.Lock()
	f.refuseMCP = true
	f.mu.Unlock()
	_, err := c.SendNotify(context.Background(), Notify{Message: "x"}, Features{})
	var re *RetryError
	if !errors.As(err, &re) || errors.Is(err, ErrGrantLost) {
		t.Fatalf("err %#v", err)
	}
	if !c.GrantValid() || c.Grant().RefreshToken == "" {
		t.Fatalf("a refused access token lost the grant: %+v", c.Grant())
	}
	f.mu.Lock()
	f.refuseMCP = false
	f.mu.Unlock()
	if _, err := c.SendNotify(context.Background(), Notify{Message: "x"}, Features{}); err != nil {
		t.Fatalf("after the server recovered: %v", err)
	}
}

func TestRefreshOutlivesItsCaller(t *testing.T) {
	f := newFake(t)
	c, _, _ := client(t, f)
	login(t, c)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Refresh(ctx, "rt-1"); err != nil {
		t.Fatalf("refresh with a cancelled caller: %v", err)
	}
	if c.Grant().RefreshToken == "rt-1" {
		t.Fatal("not rotated")
	}
}
