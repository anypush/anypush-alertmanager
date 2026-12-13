// Package bridge turns alert groups into anypush questions and their answers into silences.
package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/anypush/anypush-alertmanager/internal/metrics"
	"github.com/anypush/anypush-alertmanager/internal/payload"
	"github.com/anypush/anypush-alertmanager/internal/relay"
	"github.com/anypush/anypush-alertmanager/internal/render"
	"github.com/anypush/anypush-alertmanager/internal/silence"
	"github.com/anypush/anypush-alertmanager/internal/store"
)

// Relay is what the bridge needs of anypush.
type Relay interface {
	SendAsk(ctx context.Context, a relay.Ask, f relay.Features) (relay.Answer, error)
	GetAnswer(ctx context.Context, id int64, wait time.Duration) (relay.Answer, error)
	CancelAsk(ctx context.Context, id int64) (relay.Answer, error)
	SendNotify(ctx context.Context, n relay.Notify, f relay.Features) (relay.Sent, error)
	UploadImage(ctx context.Context, data []byte, contentType string) (string, error)
	GrantValid() bool
}

// SilenceAPI is what the bridge needs of an Alertmanager.
type SilenceAPI interface {
	Create(ctx context.Context, s silence.Silence) (string, error)
	Get(ctx context.Context, id string) (*silence.Silence, error)
	Expire(ctx context.Context, id string) error
	Alerts(ctx context.Context, ms []silence.Matcher) ([]silence.Alert, error)
	Status(ctx context.Context) error
}

// Ack modes.
const (
	ModeSilence = "silence"
	ModeLocal   = "local"
	ModeAuto    = "auto"
)

// Config is how the bridge behaves.
type Config struct {
	Host          string        // names this bridge in messages
	Choices       []string      // the buttons; the first that starts with "Ack" acks, "Snooze <d>" snoozes
	AckMode       string        // silence, local, auto
	AckSlice      time.Duration // an ack's silence length, extended while it fires
	AckMax        time.Duration // an ack's ceiling
	Expires       time.Duration // how long a question stays open
	DupWindow     time.Duration // the same notification again within this is dropped
	ReaskAfter    time.Duration // an unchanged group asks again only when its question is older than this
	StormCap      int           // open questions beyond this go into one digest
	RingCritical  bool          // ring for critical groups, once per firing episode
	Watchdog      string        // the alertname that is a heartbeat, not an alert
	Profiles      []Profile
	Hook          Hook // nil: no agent; typed replies are not offered
	FollowupLimit int  // the agent's questions per group
	FollowupSens  bool // the agent's questions need an unlocked phone
	Pictures      Pictures
}

// Profile changes the defaults for groups whose labels match.
type Profile struct {
	Name      string            `yaml:"name"`
	Match     map[string]string `yaml:"match"`
	Choices   []string          `yaml:"choices"`
	Ring      *bool             `yaml:"ring"`
	Sensitive bool              `yaml:"sensitive"`
	Notify    bool              `yaml:"notify"` // send without buttons
}

// Pictures makes the picture for a group; nil makes none.
type Pictures interface {
	Picture(ctx context.Context, m *payload.Message) (data []byte, contentType string, err error)
}

// Defaults fills what is not set.
func (c *Config) Defaults() {
	if len(c.Choices) == 0 {
		c.Choices = []string{"Ack", "Snooze 1h"}
	}
	if c.AckMode == "" {
		c.AckMode = ModeAuto
	}
	if c.AckSlice <= 0 {
		c.AckSlice = 15 * time.Minute
	}
	if c.AckMax <= 0 {
		c.AckMax = 8 * time.Hour
	}
	if c.Expires <= 0 {
		c.Expires = 24 * time.Hour
	}
	if c.DupWindow <= 0 {
		c.DupWindow = 60 * time.Second
	}
	if c.ReaskAfter <= 0 {
		c.ReaskAfter = 30 * time.Minute
	}
	if c.StormCap <= 0 {
		c.StormCap = 20
	}
	if c.Watchdog == "" {
		c.Watchdog = "Watchdog"
	}
	if c.FollowupLimit <= 0 {
		c.FollowupLimit = 3
	}
}

// Bridge is the running bridge.
type Bridge struct {
	cfg      Config
	st       *store.Store
	relay    Relay
	features relay.Features
	apiFor   func(g *Group) (SilenceAPI, error)
	log      *slog.Logger
	m        *Metrics
	now      func() time.Time
	wake     chan struct{}
	beat     func(ctx context.Context) error // the watchdog heartbeat, nil when there is none
	lostSay  func(ctx context.Context) error // tells the watchdog channel the grant is lost

	mu       sync.Mutex // guards the groups' state transitions
	mode     string     // the ack mode in force: silence or local
	lastBeat time.Time
	polling  map[int64]bool
	pollMu   sync.Mutex
	digestAt time.Time
	digestID int64
}

// Options are the bridge's collaborators.
type Options struct {
	Store    *store.Store
	Relay    Relay
	Features relay.Features
	APIFor   func(g *Group) (SilenceAPI, error)
	Log      *slog.Logger
	Metrics  *Metrics
	Now      func() time.Time
	Beat     func(ctx context.Context) error
	LostSay  func(ctx context.Context) error
}

// New makes a bridge.
func New(cfg Config, o Options) *Bridge {
	cfg.Defaults()
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Metrics == nil {
		o.Metrics = NewMetrics(metrics.New())
	}
	mode := cfg.AckMode
	if mode == ModeAuto {
		mode = ModeSilence
	}
	return &Bridge{cfg: cfg, st: o.Store, relay: o.Relay, features: o.Features, apiFor: o.APIFor, log: o.Log,
		m: o.Metrics, now: o.Now, wake: make(chan struct{}, 1), beat: o.Beat, lostSay: o.LostSay,
		mode: mode, polling: map[int64]bool{}}
}

// SetMode sets the ack mode in force (auto resolves to one of these at start).
func (b *Bridge) SetMode(mode string) { b.mu.Lock(); b.mode = mode; b.mu.Unlock() }

// SetFeatures says what the relay offers; set it before Run.
func (b *Bridge) SetFeatures(f relay.Features) { b.mu.Lock(); b.features = f; b.mu.Unlock() }

// Mode is the ack mode in force.
func (b *Bridge) Mode() string { b.mu.Lock(); defer b.mu.Unlock(); return b.mode }

// Receive keeps a webhook body. It returns once the body is on disk; the worker does the rest.
func (b *Bridge) Receive(body []byte) error {
	if _, err := b.st.Enqueue(body, b.now()); err != nil {
		return err
	}
	select {
	case b.wake <- struct{}{}:
	default:
	}
	return nil
}

// Run works the inbox, the answers and the acks until ctx ends.
func (b *Bridge) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); b.runInbox(ctx) }()
	go func() { defer wg.Done(); b.runAnswers(ctx) }()
	go func() { defer wg.Done(); b.runMaintain(ctx) }()
	wg.Wait()
}

func (b *Bridge) runInbox(ctx context.Context) {
	backoff := time.Second
	for {
		worked, err := b.WorkInbox(ctx)
		if ctx.Err() != nil {
			return
		}
		wait := 5 * time.Second
		switch {
		case err != nil:
			var re *relay.RetryError
			if errors.As(err, &re) && re.Wait > backoff {
				backoff = re.Wait
			}
			wait = jitter(backoff)
			backoff = min(backoff*2, 5*time.Minute)
		case worked:
			backoff = time.Second
			continue
		default:
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-b.wake:
		case <-time.After(wait):
		}
	}
}

func jitter(d time.Duration) time.Duration {
	n := time.Now().UnixNano() % int64(d/4+1)
	return d + time.Duration(n)
}

// WorkInbox works every waiting item, oldest first. It stops at the first one that must be tried again.
func (b *Bridge) WorkInbox(ctx context.Context) (worked bool, err error) {
	items, err := b.st.Pending(50)
	if err != nil {
		return false, err
	}
	for _, it := range items {
		if !b.relay.GrantValid() {
			return worked, relay.ErrGrantLost
		}
		gkey, err := b.handle(ctx, it, func(key string, g *Group) error {
			var save any // a nil *Group must not reach Done as a non-nil interface: it would store "null"
			if g != nil {
				save = g
			}
			if err := b.st.Done(it.Seq, key, save); err != nil {
				return fmt.Errorf("%w: %v", errSave, err)
			}
			return nil
		})
		if errors.Is(err, errSave) {
			return worked, err
		}
		if err != nil {
			var te *relay.ToolError
			if errors.As(err, &te) || errors.Is(err, errDrop) || b.now().Sub(it.Received) > 24*time.Hour {
				// Not worth trying again: the request is wrong, or the alert is a day old.
				b.log.Error("dropped a notification", "seq", it.Seq, "group", gkey, "err", err)
				b.m.Dropped.Inc("error")
				if derr := b.st.Done(it.Seq, "", nil); derr != nil {
					return worked, derr
				}
				worked = true
				continue
			}
			n, _ := b.st.Retry(it.Seq)
			b.log.Warn("will try a notification again", "seq", it.Seq, "group", gkey, "attempt", n, "err", err)
			b.m.RelayErrors.Inc("inbox")
			return worked, err
		}
		worked = true
	}
	return worked, nil
}

var (
	errDrop = errors.New("not an alert notification")
	errSave = errors.New("could not save")
)

// handle works one notification and gives done the group to save (nil when nothing is to be saved). done runs
// before the lock is let go: taking a question back ends its long poll at once, and the answer worker must then
// read the group as this notification left it, not as it was before (a resolve it did not see would keep the
// episode open, and the next one would not ring).
func (b *Bridge) handle(ctx context.Context, it store.Item, done func(string, *Group) error) (string, error) {
	msg, err := payload.Parse(it.Body)
	if err != nil {
		return "", fmt.Errorf("%w: %v", errDrop, err)
	}
	if b.isWatchdog(msg) {
		b.heartbeat(ctx)
		return "", done("", nil)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	key, g, err := b.work(ctx, it, msg)
	if err != nil {
		return key, err
	}
	return key, done(key, g)
}

// work acts on one notification for its group. It returns the group to save, or nil. The caller holds b.mu.
func (b *Bridge) work(ctx context.Context, it store.Item, msg *payload.Message) (string, *Group, error) {
	now := b.now()
	g := &Group{}
	found, err := b.st.GetGroup(msg.GroupKey, g)
	if err != nil {
		return msg.GroupKey, nil, err
	}
	if !found {
		g = &Group{Key: msg.GroupKey}
	}
	hash := msg.ContentHash()
	if found && g.Hash == hash && it.Received.Sub(g.HashAt) < b.cfg.DupWindow && it.Received.Sub(g.HashAt) >= 0 {
		b.m.Dropped.Inc("duplicate")
		b.log.Debug("dropped a duplicate", "group", msg.GroupKey)
		return msg.GroupKey, nil, nil
	}
	if found && g.Hash == hash && g.Open() && now.Sub(g.AskAt) < b.cfg.ReaskAfter {
		// Nothing changed and the question is fresh: keep it rather than ask the same again.
		g.HashAt, g.Updated = it.Received, now
		b.m.Dropped.Inc("unchanged")
		return msg.GroupKey, g, nil
	}
	prev := *g
	g.Hash, g.HashAt, g.Msg, g.Source, g.Updated = hash, it.Received, msg, msg.Source(), now
	if msg.Status == "resolved" || len(msg.Firing()) == 0 {
		if err := b.resolve(ctx, g, now); err != nil {
			*g = prev
			return msg.GroupKey, nil, err
		}
		return msg.GroupKey, g, nil
	}
	if g.Status != "firing" {
		// A new firing episode.
		g.Status, g.FiringSince, g.ResolvedAt = "firing", msg.Earliest(), time.Time{}
		if g.FiringSince.IsZero() {
			g.FiringSince = now
		}
		g.Rang, g.Pushed, g.Ack, g.LastAck, g.Agent, g.InDigest = false, false, nil, nil, nil, false
	}
	if g.Ack != nil {
		if b.ackStillHolds(ctx, g) {
			b.log.Info("acked group notified again; not asking", "group", g.Key, "by", g.Ack.By)
			return msg.GroupKey, g, nil
		}
		g.LastAck, g.Ack = g.Ack, nil
	}
	if err := b.ask(ctx, g, now); err != nil {
		*g = prev
		return msg.GroupKey, nil, err
	}
	return msg.GroupKey, g, nil
}

func (b *Bridge) isWatchdog(m *payload.Message) bool {
	for _, a := range m.Alerts {
		if a.Labels["alertname"] != b.cfg.Watchdog {
			return false
		}
	}
	return true
}

// heartbeat passes the Watchdog alert on to the watchdog channel, at most once a minute, while the bridge is
// connected: anything that stops in the chain stops the heartbeat.
func (b *Bridge) heartbeat(ctx context.Context) {
	b.m.LastWatchdog.Set(float64(b.now().Unix()))
	if b.beat == nil || !b.relay.GrantValid() {
		return
	}
	b.mu.Lock()
	if b.now().Sub(b.lastBeat) < time.Minute {
		b.mu.Unlock()
		return
	}
	b.lastBeat = b.now()
	b.mu.Unlock()
	if err := b.beat(ctx); err != nil {
		b.log.Warn("the watchdog heartbeat failed", "err", err)
		b.m.RelayErrors.Inc("heartbeat")
		return
	}
	b.m.Heartbeats.Inc()
}

// GrantLost tells the watchdog channel, once, that anypush no longer takes this bridge.
func (b *Bridge) GrantLost(ctx context.Context) {
	b.log.Error("the anypush connection is lost: run login again")
	if b.lostSay == nil {
		return
	}
	if err := b.lostSay(ctx); err != nil {
		b.log.Warn("could not tell the watchdog channel", "err", err)
	}
}

// profile finds the profile for a group.
func (b *Bridge) profile(m *payload.Message) *Profile {
	for i := range b.cfg.Profiles {
		p := &b.cfg.Profiles[i]
		ok := true
		for k, v := range p.Match {
			if m.CommonLabels[k] != v && m.GroupLabels[k] != v {
				ok = false
				break
			}
		}
		if ok {
			return p
		}
	}
	return nil
}

func idem(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "am-" + hex.EncodeToString(h[:])[:32]
}

// ask sends the group's question, taking an open one back first.
func (b *Bridge) ask(ctx context.Context, g *Group, now time.Time) error {
	msg := g.Msg
	p := b.profile(msg)
	sev := msg.Severity()
	// critical and warning ask; info and severities the bridge does not know are a quiet message. A group with
	// no severity at all is asked like a warning: many rules carry none.
	notifyOnly := true
	switch sev {
	case "", "critical", "page", "error", "warning", "high", "major", "minor":
		notifyOnly = false
	}
	if p != nil && p.Notify {
		notifyOnly = true
	}
	if g.Open() {
		if _, err := b.relay.CancelAsk(ctx, g.AskID); err != nil && !isToolErr(err) {
			return err
		}
		b.m.Asks.Inc(sevLabel(sev), "replaced")
		g.AskID = 0
	}
	title := render.Title(msg)
	body := render.Body(msg, b.bodyContext(g, now))
	image := b.picture(ctx, msg)
	if notifyOnly {
		_, err := b.relay.SendNotify(ctx, relay.Notify{Message: body, Title: title, Priority: "low", Link: firstLink(msg),
			Image: image, IdempotencyKey: idem(g.Key, "notify", msg.ContentHash())}, b.features)
		if err != nil {
			return err
		}
		g.Pushed = true
		b.m.Asks.Inc(sevLabel(sev), "notify")
		return nil
	}
	if !g.Open() && b.openCount(g.Key) >= b.cfg.StormCap {
		g.InDigest = true
		b.m.Asks.Inc(sevLabel(sev), "digest")
		b.scheduleDigest()
		return nil
	}
	choices := b.cfg.Choices
	sensitive := false
	ring := b.cfg.RingCritical && (sev == "critical" || sev == "page") && !g.Rang
	if p != nil {
		if len(p.Choices) > 0 {
			choices = p.Choices
		}
		if p.Ring != nil {
			ring = *p.Ring && !g.Rang
		}
		sensitive = p.Sensitive
	}
	a := relay.Ask{Question: body, Title: title, Choices: choices, Reply: b.cfg.Hook != nil,
		Expires: fmtDuration(b.cfg.Expires), Sensitive: sensitive, Image: image, Ring: ring,
		IdempotencyKey: idem(g.Key, "ask", msg.FiringSet(), fmt.Sprint(g.AskSends+1))}
	res, err := b.relay.SendAsk(ctx, a, b.features)
	if err != nil {
		return err
	}
	g.AskSends++
	g.AskID, g.AskAt, g.Pushed, g.InDigest = res.ID, now, true, false
	if ring {
		g.Rang = true
	}
	if res.RingLowered {
		b.m.RingLowered.Inc()
	}
	b.m.Asks.Inc(sevLabel(sev), "asked")
	b.log.Info("asked", "group", g.Key, "ask", res.ID, "title", title, "ring", ring && !res.RingLowered)
	return nil
}

func isToolErr(err error) bool {
	var te *relay.ToolError
	return errors.As(err, &te)
}

func sevLabel(s string) string {
	switch s {
	case "critical", "page", "warning", "error", "info":
		return s
	}
	return "other"
}

func firstLink(m *payload.Message) string {
	for _, l := range render.Links(m) {
		if strings.HasPrefix(l, "https://") {
			return l
		}
	}
	return ""
}

func (b *Bridge) bodyContext(g *Group, now time.Time) render.Context {
	c := render.Context{Now: now}
	if g.LastAck != nil {
		if g.LastAck.StillFor > 0 {
			c.StillFor = g.LastAck.StillFor
		} else {
			c.LastAckBy, c.LastAckAt = g.LastAck.By, g.LastAck.At
		}
	}
	return c
}

func (b *Bridge) picture(ctx context.Context, m *payload.Message) string {
	if b.cfg.Pictures == nil {
		return ""
	}
	// The picture is made under the bridge's lock: keep it short, a question without one is fine.
	pctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	data, ct, err := b.cfg.Pictures.Picture(pctx, m)
	if err != nil || len(data) == 0 {
		if err != nil {
			b.log.Info("no picture", "group", m.GroupKey, "err", err)
		}
		return ""
	}
	img, err := b.relay.UploadImage(pctx, data, ct)
	if err != nil {
		b.log.Warn("the picture upload failed", "err", err)
		return ""
	}
	return img
}

func fmtDuration(d time.Duration) string {
	if d%time.Hour == 0 {
		return fmt.Sprintf("%dh", int(d/time.Hour))
	}
	return fmt.Sprintf("%dm", int(d/time.Minute))
}

// openCount counts the groups with an open question, other than key.
func (b *Bridge) openCount(key string) int {
	n := 0
	_ = b.st.Groups(func(k string, raw []byte) error {
		if k == key {
			return nil
		}
		var g Group
		if json.Unmarshal(raw, &g) == nil && g.Open() {
			n++
		}
		return nil
	})
	return n
}

// resolve ends a group's episode: the question taken back, the silences expired, a resolved push.
func (b *Bridge) resolve(ctx context.Context, g *Group, now time.Time) error {
	if g.Status == "resolved" {
		return nil
	}
	if g.Open() {
		if _, err := b.relay.CancelAsk(ctx, g.AskID); err != nil && !isToolErr(err) {
			return err
		}
		g.AskID = 0
	}
	if g.Agent != nil && g.Agent.AskID > 0 {
		if _, err := b.relay.CancelAsk(ctx, g.Agent.AskID); err != nil && !isToolErr(err) {
			return err
		}
		g.Agent.AskID = 0
	}
	if g.Ack != nil && len(g.Ack.Silences) > 0 {
		if api, err := b.apiFor(g); err == nil {
			for _, id := range g.Ack.Silences {
				if err := api.Expire(ctx, id); err != nil {
					b.log.Warn("could not expire a silence; it ends by itself", "silence", id, "err", err)
				}
			}
		}
	}
	if g.Pushed && g.Msg != nil {
		title := render.Clip("Resolved: "+render.Title(g.Msg), render.MaxTitle)
		text := render.Resolved(g.Msg, g.FiringSince, now)
		if g.Ack != nil {
			text += " " + ackWords(g.Ack) + "."
		}
		_, err := b.relay.SendNotify(ctx, relay.Notify{Message: text, Title: title, Priority: "low",
			IdempotencyKey: idem(g.Key, "resolved", g.FiringSince.Format(time.RFC3339Nano))}, b.features)
		if err != nil {
			return err
		}
		b.m.Outcomes.Inc(outcomeOf(g))
	}
	if g.InDigest {
		b.scheduleDigest()
	}
	g.Status, g.ResolvedAt, g.Ack, g.LastAck, g.InDigest = "resolved", now, nil, nil, false
	b.log.Info("resolved", "group", g.Key)
	return nil
}

func outcomeOf(g *Group) string {
	switch {
	case g.Agent != nil:
		return "agent"
	case g.Ack != nil && g.Ack.Kind == KindSnooze:
		return "snoozed"
	case g.Ack != nil:
		return "acked"
	}
	return "unanswered"
}

func ackWords(a *Ack) string {
	switch a.Kind {
	case KindSnooze:
		return "Snoozed by " + a.By
	default:
		return "Acked by " + a.By
	}
}

// sortedGroups loads every group, newest question first.
func (b *Bridge) sortedGroups() []*Group {
	var out []*Group
	_ = b.st.Groups(func(_ string, raw []byte) error {
		var g Group
		if json.Unmarshal(raw, &g) == nil {
			out = append(out, &g)
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].AskAt.After(out[j].AskAt) })
	return out
}
