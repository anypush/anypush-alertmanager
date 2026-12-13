package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/anypush/anypush-alertmanager/internal/config"
)

// anypush refuses device clients whose name could pass for its own; the bridge then registers as "Alertmanager".
func TestLoginFallsBackToThePlainNameWhenTheHostNameIsRefused(t *testing.T) {
	var mu sync.Mutex
	var names []string
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"resource": srv.URL + "/mcp", "authorization_servers": []string{srv.URL + "/h/oauth"}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server/h/oauth", func(w http.ResponseWriter, r *http.Request) {
		b := srv.URL
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": b + "/h/oauth", "token_endpoint": b + "/h/oauth/token",
			"registration_endpoint": b + "/h/oauth/register", "device_authorization_endpoint": b + "/h/oauth/device_authorization"})
	})
	mux.HandleFunc("/h/oauth/register", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name string `json:"client_name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		names = append(names, body.Name)
		mu.Unlock()
		if strings.Contains(strings.ToLower(body.Name), "admin") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"invalid_client_metadata","error_description":"name refused"}`)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"client_id":"c1"}`)
	})
	mux.HandleFunc("/h/oauth/device_authorization", func(w http.ResponseWriter, r *http.Request) {
		// Ends the test's login: the part under test is the registration.
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":"temporarily_unavailable"}`)
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()

	cfg := &config.Config{StateDir: t.TempDir()}
	cfg.Anypush.URL = srv.URL
	cfg.Anypush.Name = "Alertmanager (sysadmin-01)"
	a := &app{cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil)), out: io.Discard, errw: io.Discard}
	if err := a.open(); err != nil {
		t.Fatal(err)
	}
	defer a.st.Close()
	if err := a.login(context.Background(), false); err == nil {
		t.Fatal("the fake ends the login with an error")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(names) != 2 || names[1] != "Alertmanager" {
		t.Fatalf("registered as %q, want the refused name then %q", names, "Alertmanager")
	}
	if got := a.cl.Grant().ClientID; got != "c1" {
		t.Fatalf("client id %q, want c1", got)
	}
}
