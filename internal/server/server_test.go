package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

type recv struct {
	got [][]byte
	err error
}

func (r *recv) Receive(b []byte) error {
	if r.err != nil {
		return r.err
	}
	r.got = append(r.got, b)
	return nil
}

func body(t *testing.T) string {
	raw, err := os.ReadFile("../payload/testdata/alertmanager.json")
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func serve(s *Server, method, path, auth, b string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(b))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	return w
}

func newServer(r *recv) *Server {
	return &Server{Recv: r, Token: "s3cret", Username: "am", Password: "pw",
		Ready: func() (bool, string) { return false, "not connected: run login" },
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)), Now: time.Now}
}

func TestWebhookAuth(t *testing.T) {
	r := &recv{}
	s := newServer(r)
	b := body(t)
	for _, c := range []struct {
		auth string
		want int
	}{
		{"", 401}, {"Bearer wrong", 401}, {"Bearer s3cret", 200}, {"Basic YW06cHc=", 200}, {"Basic YW06eHg=", 401},
	} {
		if w := serve(s, "POST", "/webhook", c.auth, b); w.Code != c.want {
			t.Errorf("%q: %d want %d", c.auth, w.Code, c.want)
		}
	}
	if len(r.got) != 2 {
		t.Fatalf("kept %d", len(r.got))
	}
}

func TestWebhookRefusals(t *testing.T) {
	r := &recv{}
	s := newServer(r)
	ok := "Bearer s3cret"
	if w := serve(s, "GET", "/webhook", ok, ""); w.Code != 405 {
		t.Errorf("GET %d", w.Code)
	}
	if w := serve(s, "POST", "/other", ok, body(t)); w.Code != 404 {
		t.Errorf("path %d", w.Code)
	}
	if w := serve(s, "POST", "/webhook", ok, `{"message":"hi"}`); w.Code != 400 {
		t.Errorf("shape %d", w.Code)
	}
	big := `{"groupKey":"k","status":"firing","alerts":[{"labels":{"x":"` + strings.Repeat("a", 1<<20) + `"}}]}`
	if w := serve(s, "POST", "/webhook", ok, big); w.Code != 413 {
		t.Errorf("big %d", w.Code)
	}
	if len(r.got) != 0 {
		t.Fatal("kept a refused body")
	}
}

func TestDiskFailureAsksTheSenderToRetry(t *testing.T) {
	// Alertmanager retries 5xx until its flush deadline and never retries 4xx.
	s := newServer(&recv{err: errors.New("disk full")})
	if w := serve(s, "POST", "/webhook", "Bearer s3cret", body(t)); w.Code != 503 {
		t.Fatalf("%d", w.Code)
	}
}

func TestReadyz(t *testing.T) {
	s := newServer(&recv{})
	w := serve(s, "GET", "/readyz", "", "")
	if w.Code != 503 || !strings.Contains(w.Body.String(), "run login") {
		t.Fatalf("%d %q", w.Code, w.Body.String())
	}
	if w := serve(s, "GET", "/healthz", "", ""); w.Code != 200 {
		t.Fatalf("healthz %d", w.Code)
	}
}

func TestNoAuthConfiguredAcceptsAll(t *testing.T) {
	r := &recv{}
	s := newServer(r)
	s.Token, s.Username = "", ""
	if w := serve(s, "POST", "/", "", body(t)); w.Code != http.StatusOK {
		t.Fatalf("%d", w.Code)
	}
}

func sign(key, msg string) string {
	m := hmac.New(sha256.New, []byte(key))
	m.Write([]byte(msg))
	return hex.EncodeToString(m.Sum(nil))
}

func TestGrafanaHMAC(t *testing.T) {
	r := &recv{}
	s := newServer(r)
	s.HMACKey = "k"
	b := body(t)
	req := func(sig, ts string) int {
		q := httptest.NewRequest("POST", "/webhook", strings.NewReader(b))
		q.Header.Set("Authorization", "Bearer s3cret")
		if sig != "" {
			q.Header.Set("X-Grafana-Alerting-Signature", sig)
		}
		if ts != "" {
			q.Header.Set("X-Ts", ts)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, q)
		return w.Code
	}
	if c := req("", ""); c != 401 {
		t.Errorf("unsigned %d", c)
	}
	if c := req(sign("k", b), ""); c != 200 {
		t.Errorf("signed %d", c)
	}
	if c := req(sign("other", b), ""); c != 401 {
		t.Errorf("wrong key %d", c)
	}
	s.HMACTimestampHeader = "X-Ts"
	now := time.Now().Unix()
	ts := strconv.FormatInt(now, 10)
	if c := req(sign("k", ts+":"+b), ts); c != 200 {
		t.Errorf("timestamped %d", c)
	}
	old := strconv.FormatInt(now-3600, 10)
	if c := req(sign("k", old+":"+b), old); c != 401 {
		t.Errorf("replayed %d", c)
	}
	if c := req(sign("k", b), ts); c != 401 {
		t.Errorf("timestamp not signed %d", c)
	}
}
