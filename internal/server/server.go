// Package server is the bridge's HTTP side: the webhook Alertmanager and Grafana post to, metrics and health.
package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/anypush/anypush-alertmanager/internal/metrics"
	"github.com/anypush/anypush-alertmanager/internal/payload"
)

// Receiver keeps a webhook body durably.
type Receiver interface {
	Receive(body []byte) error
}

// Server serves the webhook, /metrics, /healthz and /readyz.
type Server struct {
	Recv     Receiver
	Token    string // bearer token; empty with no username means no auth
	Username string
	Password string
	// Grafana's webhook HMAC (hex SHA-256 of the body, or of "<timestamp>:<body>" when a timestamp header is set).
	// When a key is set, every request must carry a good signature, in addition to the token or basic auth.
	HMACKey             string
	HMACHeader          string // default X-Grafana-Alerting-Signature
	HMACTimestampHeader string
	Ready               func() (bool, string)
	Metrics             *metrics.Registry
	Requests            *metrics.Vec // by code
	Last                *metrics.Vec // last webhook time
	Log                 *slog.Logger
	Now                 func() time.Time
}

// Handler is the HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.webhook)
	mux.HandleFunc("/webhook", s.webhook)
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		if s.Metrics != nil {
			s.Metrics.Write(w)
		}
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		ok, why := s.Ready()
		if !ok {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, why+"\n")
			return
		}
		_, _ = io.WriteString(w, "ok\n")
	})
	return mux
}

// maxSkew is how far a signed timestamp may be from now.
const maxSkew = 5 * time.Minute

// signed checks Grafana's HMAC over the body.
func (s *Server) signed(r *http.Request, body []byte) bool {
	if s.HMACKey == "" {
		return true
	}
	h := s.HMACHeader
	if h == "" {
		h = "X-Grafana-Alerting-Signature"
	}
	got, err := hex.DecodeString(strings.TrimSpace(r.Header.Get(h)))
	if err != nil || len(got) != sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, []byte(s.HMACKey))
	if s.HMACTimestampHeader != "" {
		ts := r.Header.Get(s.HMACTimestampHeader)
		sec, err := strconv.ParseInt(ts, 10, 64)
		if err != nil {
			return false
		}
		if d := s.Now().Sub(time.Unix(sec, 0)); d > maxSkew || d < -maxSkew {
			return false
		}
		mac.Write([]byte(ts + ":"))
	}
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

func (s *Server) authorized(r *http.Request) bool {
	if s.Token == "" && s.Username == "" {
		return true
	}
	if s.Token != "" {
		if tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok &&
			subtle.ConstantTimeCompare([]byte(strings.TrimSpace(tok)), []byte(s.Token)) == 1 {
			return true
		}
	}
	if s.Username != "" {
		if u, p, ok := r.BasicAuth(); ok {
			uok := subtle.ConstantTimeCompare([]byte(u), []byte(s.Username))
			pok := subtle.ConstantTimeCompare([]byte(p), []byte(s.Password))
			if uok&pok == 1 {
				return true
			}
		}
	}
	return false
}

func (s *Server) webhook(w http.ResponseWriter, r *http.Request) {
	code := s.serveWebhook(w, r)
	if s.Requests != nil {
		s.Requests.Inc(strconv.Itoa(code))
	}
}

func (s *Server) serveWebhook(w http.ResponseWriter, r *http.Request) int {
	fail := func(code int, msg string) int {
		http.Error(w, msg, code)
		return code
	}
	if r.URL.Path != "/" && r.URL.Path != "/webhook" {
		return fail(http.StatusNotFound, "not found")
	}
	// Grafana's webhook may be set to PUT.
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		w.Header().Set("Allow", "POST, PUT")
		return fail(http.StatusMethodNotAllowed, "POST an Alertmanager or Grafana webhook here")
	}
	if !s.authorized(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="anypush-alertmanager"`)
		return fail(http.StatusUnauthorized, "unauthorized")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, payload.MaxBody))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return fail(http.StatusRequestEntityTooLarge, "the body is larger than 1 MiB; set max_alerts on the receiver")
		}
		return fail(http.StatusBadRequest, "could not read the body")
	}
	if !s.signed(r, body) {
		return fail(http.StatusUnauthorized, "bad or missing HMAC signature")
	}
	// Check the shape before keeping it, so a wrong sender hears so now rather than in the log.
	if _, err := payload.Parse(body); err != nil {
		return fail(http.StatusBadRequest, err.Error())
	}
	if err := s.Recv.Receive(body); err != nil {
		// Not on disk: the sender must try again.
		s.Log.Error("could not keep a webhook", "err", err)
		return fail(http.StatusServiceUnavailable, "could not keep it; try again")
	}
	if s.Last != nil {
		s.Last.Set(float64(s.Now().Unix()))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "kept"})
	return http.StatusOK
}
