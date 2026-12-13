package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anypush/anypush-alertmanager/internal/relay"
	"github.com/anypush/anypush-alertmanager/internal/silence"
	"github.com/anypush/anypush-alertmanager/internal/store"
)

// clock is a settable time.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }
func newClock() *clock               { return &clock{t: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)} }

// fakeRelay records what the bridge sends to anypush.
type fakeRelay struct {
	mu       sync.Mutex
	next     int64
	asks     []relay.Ask
	askIDs   []int64
	notifies []relay.Notify
	cancels  []int64
	fail     error // returned by the next SendAsk/SendNotify, then cleared
	lost     bool
	keys     map[string]int64 // idempotency key -> id, like the platform
	onCancel func(id int64)   // runs after a question is taken back, as the relay's long poll would end
}

func (r *fakeRelay) take() error {
	err := r.fail
	r.fail = nil
	return err
}

func (r *fakeRelay) SendAsk(_ context.Context, a relay.Ask, f relay.Features) (relay.Answer, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.take(); err != nil {
		return relay.Answer{}, err
	}
	if f.IdempotencyKey && a.IdempotencyKey != "" {
		if id, ok := r.keys[a.IdempotencyKey]; ok {
			return relay.Answer{ID: id, Status: "waiting"}, nil
		}
	}
	r.next++
	if r.keys == nil {
		r.keys = map[string]int64{}
	}
	r.keys[a.IdempotencyKey] = r.next
	r.asks = append(r.asks, a)
	r.askIDs = append(r.askIDs, r.next)
	return relay.Answer{ID: r.next, Status: "waiting"}, nil
}

func (r *fakeRelay) GetAnswer(context.Context, int64, time.Duration) (relay.Answer, error) {
	return relay.Answer{Status: "waiting"}, nil
}

func (r *fakeRelay) CancelAsk(_ context.Context, id int64) (relay.Answer, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cancels = append(r.cancels, id)
	if r.onCancel != nil {
		r.onCancel(id)
	}
	return relay.Answer{ID: id, Status: "cancelled"}, nil
}

func (r *fakeRelay) SendNotify(_ context.Context, n relay.Notify, _ relay.Features) (relay.Sent, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.take(); err != nil {
		return relay.Sent{}, err
	}
	r.next++
	r.notifies = append(r.notifies, n)
	return relay.Sent{ID: r.next}, nil
}

func (r *fakeRelay) UploadImage(context.Context, []byte, string) (string, error) { return "img-1", nil }
func (r *fakeRelay) GrantValid() bool                                            { r.mu.Lock(); defer r.mu.Unlock(); return !r.lost }

func (r *fakeRelay) counts() (asks, notifies, cancels int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.asks), len(r.notifies), len(r.cancels)
}

func (r *fakeRelay) lastNotify() relay.Notify {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.notifies) == 0 {
		return relay.Notify{}
	}
	return r.notifies[len(r.notifies)-1]
}

func (r *fakeRelay) lastAsk() (relay.Ask, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.asks) == 0 {
		return relay.Ask{}, 0
	}
	return r.asks[len(r.asks)-1], r.askIDs[len(r.askIDs)-1]
}

// fakeAM behaves like Alertmanager v0.35's silence and alert APIs where the bridge depends on it: a silence
// update keeps its id only with identical matchers and, when active, an unchanged startsAt; anything else makes a
// new silence and expires the old one; an expired silence is never updated; an end in the past is refused.
type fakeAM struct {
	mu      sync.Mutex
	now     func() time.Time
	sil     map[string]*silence.Silence
	order   []string
	alerts  map[string]map[string]string // fingerprint -> labels, the alerts that fire
	n       int
	down    bool
	creates int
	expires int
}

func newFakeAM(now func() time.Time) *fakeAM {
	return &fakeAM{now: now, sil: map[string]*silence.Silence{}, alerts: map[string]map[string]string{}}
}

func (f *fakeAM) state(s *silence.Silence) string {
	now := f.now()
	switch {
	case !now.Before(s.EndsAt):
		return "expired"
	case now.Before(s.StartsAt):
		return "pending"
	}
	return "active"
}

func sameMatchers(a, b []silence.Matcher) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (f *fakeAM) Create(_ context.Context, s silence.Silence) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return "", errors.New("connection refused")
	}
	now := f.now()
	if s.StartsAt.IsZero() {
		s.StartsAt = now
	}
	if !s.EndsAt.After(s.StartsAt) {
		return "", errors.New("400: start time must be before end time")
	}
	if s.EndsAt.Before(now) {
		return "", errors.New("400: end time can't be in the past")
	}
	if len(s.Matchers) == 0 {
		return "", errors.New("400: no matchers")
	}
	f.creates++
	if s.ID != "" {
		prev, ok := f.sil[s.ID]
		if !ok {
			return "", errors.New("404: silence not found")
		}
		st := f.state(prev)
		can := sameMatchers(prev.Matchers, s.Matchers) &&
			((st == "active" && prev.StartsAt.Truncate(time.Second).Equal(s.StartsAt.Truncate(time.Second))) ||
				(st == "pending" && !s.StartsAt.Before(now)))
		if can {
			prev.EndsAt, prev.Comment, prev.CreatedBy = s.EndsAt, s.Comment, s.CreatedBy
			return prev.ID, nil
		}
		if st != "expired" {
			prev.EndsAt = now
		}
	}
	f.n++
	s.ID = fmt.Sprintf("sil-%d", f.n)
	s.Status = nil
	cp := s
	cp.Matchers = append([]silence.Matcher(nil), s.Matchers...)
	f.sil[s.ID] = &cp
	f.order = append(f.order, s.ID)
	return s.ID, nil
}

func (f *fakeAM) Get(_ context.Context, id string) (*silence.Silence, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return nil, errors.New("connection refused")
	}
	s, ok := f.sil[id]
	if !ok {
		return nil, errors.New("404: silence not found")
	}
	cp := *s
	cp.Status = &struct {
		State string `json:"state"`
	}{f.state(s)}
	return &cp, nil
}

func (f *fakeAM) Expire(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return errors.New("connection refused")
	}
	s, ok := f.sil[id]
	if !ok {
		return errors.New("404")
	}
	if f.state(s) == "expired" {
		return errors.New("400: silence already expired")
	}
	s.EndsAt = f.now()
	f.expires++
	return nil
}

func matches(ms []silence.Matcher, labels map[string]string) bool {
	for _, m := range ms {
		if labels[m.Name] != m.Value {
			return false
		}
	}
	return true
}

func (f *fakeAM) Alerts(_ context.Context, ms []silence.Matcher) ([]silence.Alert, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return nil, errors.New("connection refused")
	}
	var out []silence.Alert
	for fp, labels := range f.alerts {
		if !matches(ms, labels) {
			continue
		}
		a := silence.Alert{Fingerprint: fp, Labels: labels}
		a.Status.State = "active"
		for _, id := range f.order {
			s := f.sil[id]
			if f.state(s) == "active" && matches(s.Matchers, labels) {
				a.Status.State = "suppressed"
				a.Status.SilencedBy = append(a.Status.SilencedBy, id)
			}
		}
		out = append(out, a)
	}
	return out, nil
}

func (f *fakeAM) Status(context.Context) error {
	if f.down {
		return errors.New("connection refused")
	}
	return nil
}

// active lists the silences that are in force.
func (f *fakeAM) active() []*silence.Silence {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*silence.Silence
	for _, id := range f.order {
		if s := f.sil[id]; f.state(s) == "active" {
			out = append(out, s)
		}
	}
	return out
}

func (f *fakeAM) fire(labels map[string]string) {
	f.mu.Lock()
	f.alerts[fmt.Sprint(labels)] = labels
	f.mu.Unlock()
}

func (f *fakeAM) clear(labels map[string]string) {
	f.mu.Lock()
	delete(f.alerts, fmt.Sprint(labels))
	f.mu.Unlock()
}

// rig is a bridge with fakes around it.
type rig struct {
	t     *testing.T
	b     *Bridge
	st    *store.Store
	clk   *clock
	relay *fakeRelay
	am    *fakeAM
	beats int
	said  int
}

func newRig(t *testing.T, cfg Config) *rig {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	r := &rig{t: t, st: st, clk: newClock(), relay: &fakeRelay{}}
	r.am = newFakeAM(r.clk.Now)
	if cfg.AckMode == "" {
		cfg.AckMode = ModeSilence
	}
	r.b = New(cfg, Options{Store: st, Relay: r.relay, Features: relay.Features{IdempotencyKey: true},
		APIFor: func(*Group) (SilenceAPI, error) { return r.am, nil },
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)), Now: r.clk.Now,
		Beat:    func(context.Context) error { r.beats++; return nil },
		LostSay: func(context.Context) error { r.said++; return nil }})
	return r
}

// alert is one alert of a test payload.
type alert struct {
	labels map[string]string
	status string
}

// send delivers a webhook body and works the inbox.
func (r *rig) send(status string, groupLabels map[string]string, alerts ...alert) error {
	r.t.Helper()
	body := r.body(status, groupLabels, alerts...)
	if err := r.b.Receive(body); err != nil {
		r.t.Fatal(err)
	}
	_, err := r.b.WorkInbox(context.Background())
	return err
}

func groupKey(gl map[string]string) string {
	parts := make([]string, 0, len(gl))
	for _, k := range sortedKeys(gl) {
		parts = append(parts, fmt.Sprintf("%s=%q", k, gl[k]))
	}
	return "{}:{" + strings.Join(parts, ", ") + "}"
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func (r *rig) body(status string, gl map[string]string, alerts ...alert) []byte {
	var as []map[string]any
	common := map[string]string{}
	for i, a := range alerts {
		st := a.status
		if st == "" {
			st = status
		}
		as = append(as, map[string]any{"status": st, "labels": a.labels,
			"annotations": map[string]string{"summary": "something is slow"},
			"startsAt":    r.clk.Now().Add(-3 * time.Minute).Format(time.RFC3339), "endsAt": "0001-01-01T00:00:00Z",
			"generatorURL": "http://prometheus:9090/graph?g0.expr=up+%3D%3D+0", "fingerprint": fmt.Sprintf("fp%d%v", i, a.labels)})
		if i == 0 {
			for k, v := range a.labels {
				common[k] = v
			}
		} else {
			for k, v := range common {
				if a.labels[k] != v {
					delete(common, k)
				}
			}
		}
	}
	raw, _ := json.Marshal(map[string]any{"version": "4", "groupKey": groupKey(gl), "status": status,
		"receiver": "anypush", "groupLabels": gl, "commonLabels": common, "commonAnnotations": map[string]string{},
		"externalURL": "http://alertmanager:9093", "alerts": as})
	return raw
}

func (r *rig) group(gl map[string]string) *Group {
	r.t.Helper()
	g := &Group{}
	found, err := r.st.GetGroup(groupKey(gl), g)
	if err != nil || !found {
		r.t.Fatalf("group %v not stored (found %v, err %v)", gl, found, err)
	}
	return g
}

func (r *rig) answer(gl map[string]string, text, by string) {
	r.t.Helper()
	g := r.group(gl)
	if !g.Open() {
		r.t.Fatalf("group %v has no open question", gl)
	}
	ans := text
	if err := r.b.OnAnswer(context.Background(), g.Key, g.AskID, false,
		relay.Answer{ID: g.AskID, Status: "answered", Answer: &ans, AnsweredBy: by}); err != nil {
		r.t.Fatal(err)
	}
}
