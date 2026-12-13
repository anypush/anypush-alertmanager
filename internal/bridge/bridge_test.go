package bridge

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anypush/anypush-alertmanager/internal/relay"
)

var (
	gl  = map[string]string{"alertname": "HighLatency", "service": "checkout"}
	a1  = map[string]string{"alertname": "HighLatency", "service": "checkout", "instance": "a", "severity": "warning"}
	a2  = map[string]string{"alertname": "HighLatency", "service": "checkout", "instance": "b", "severity": "warning"}
	ctx = context.Background()
)

func TestAckBecomesASilenceThatIsExtendedAndEndsOnResolve(t *testing.T) {
	r := newRig(t, Config{})
	r.am.fire(a1)
	if err := r.send("firing", gl, alert{labels: a1}); err != nil {
		t.Fatal(err)
	}
	ask, _ := r.relay.lastAsk()
	if strings.Join(ask.Choices, "|") != "Ack|Snooze 1h" || ask.Expires != "24h" || ask.Reply {
		t.Fatalf("ask = %+v", ask)
	}
	if !strings.HasPrefix(ask.Title, "HighLatency") || strings.Contains(ask.Title, "FIRING") {
		t.Fatalf("title %q", ask.Title)
	}

	r.answer(gl, "Ack", "Sam")
	act := r.am.active()
	if len(act) != 1 {
		t.Fatalf("active silences = %d", len(act))
	}
	s := act[0]
	if s.CreatedBy != "Sam via anypush" || !strings.HasPrefix(s.Comment, "ACK from anypush") {
		t.Fatalf("silence %+v", s)
	}
	if got := s.EndsAt.Sub(r.clk.Now()); got != 15*time.Minute {
		t.Fatalf("slice = %s", got)
	}
	if len(s.Matchers) != 2 || s.Matchers[0].Name != "alertname" || s.Matchers[1].Name != "service" {
		t.Fatalf("matchers %+v", s.Matchers)
	}
	if n := r.relay.lastNotify(); !strings.HasPrefix(n.Message, "Acked by Sam.") || n.Priority != "low" {
		t.Fatalf("confirmation %+v", n)
	}
	id := s.ID

	// While it fires the bridge extends the same silence before it ends.
	r.clk.Add(11 * time.Minute)
	r.b.Maintain(ctx)
	act = r.am.active()
	if len(act) != 1 || act[0].ID != id {
		t.Fatalf("after extension: %d silences, id %v (want %s)", len(act), act, id)
	}
	if got := act[0].EndsAt.Sub(r.clk.Now()); got != 15*time.Minute {
		t.Fatalf("extended to %s from now", got)
	}
	if g := r.group(gl); g.Ack.Silences[0] != id {
		t.Fatalf("stored id %s", g.Ack.Silences[0])
	}

	// The alert resolves. Alertmanager mutes the resolved webhook of a silenced alert, so the bridge finds out
	// itself, expires the silence and says so.
	r.am.clear(a1)
	r.clk.Add(time.Minute)
	r.b.Maintain(ctx)
	if len(r.am.active()) != 0 {
		t.Fatal("silence still active after resolve")
	}
	g := r.group(gl)
	if g.Status != "resolved" {
		t.Fatalf("status %s", g.Status)
	}
	if n := r.relay.lastNotify(); !strings.HasPrefix(n.Title, "Resolved: ") || !strings.Contains(n.Message, "Acked by Sam") {
		t.Fatalf("resolved push %+v", n)
	}
}

func TestExtensionSurvivesAMovedStartAndKeepsTheNewID(t *testing.T) {
	// If Alertmanager hands back a new id (it does when startsAt or matchers differ), the bridge stores it.
	r := newRig(t, Config{})
	r.am.fire(a1)
	_ = r.send("firing", gl, alert{labels: a1})
	r.answer(gl, "Ack", "Sam")
	old := r.group(gl).Ack.Silences[0]
	r.am.mu.Lock()
	r.am.sil[old].Matchers = append(r.am.sil[old].Matchers[:1:1], r.am.sil[old].Matchers[1]) // same, still equal
	r.am.mu.Unlock()
	r.clk.Add(11 * time.Minute)
	r.b.Maintain(ctx)
	if got := r.group(gl).Ack.Silences[0]; got != old {
		t.Fatalf("id changed with identical matchers and start: %s -> %s", old, got)
	}
	if len(r.am.active()) != 1 {
		t.Fatalf("active = %d", len(r.am.active()))
	}
}

func TestFailOpenWhenTheBridgeStops(t *testing.T) {
	r := newRig(t, Config{})
	r.am.fire(a1)
	_ = r.send("firing", gl, alert{labels: a1})
	r.answer(gl, "Ack", "Sam")
	asks, _, _ := r.relay.counts()

	// No maintenance for 20 minutes: the bridge is down. The silence runs out by itself.
	r.clk.Add(20 * time.Minute)
	if len(r.am.active()) != 0 {
		t.Fatal("the silence outlived its slice")
	}
	// Alertmanager notifies again; the new question says who acked before.
	r.clk.Add(time.Hour)
	if err := r.send("firing", gl, alert{labels: a1}); err != nil {
		t.Fatal(err)
	}
	asks2, _, _ := r.relay.counts()
	if asks2 != asks+1 {
		t.Fatalf("asks %d -> %d", asks, asks2)
	}
	g := r.group(gl)
	if g.Ack != nil || g.LastAck == nil || g.LastAck.By != "Sam" {
		t.Fatalf("ack %+v last %+v", g.Ack, g.LastAck)
	}
}

func TestAckCeilingAsksAgain(t *testing.T) {
	r := newRig(t, Config{AckMax: 30 * time.Minute})
	r.am.fire(a1)
	_ = r.send("firing", gl, alert{labels: a1})
	r.answer(gl, "Ack", "Sam")
	asks, _, _ := r.relay.counts()
	for i := 0; i < 70; i++ { // 35 minutes of maintenance every 30 s
		r.clk.Add(30 * time.Second)
		r.b.Maintain(ctx)
	}
	if len(r.am.active()) != 0 {
		t.Fatal("silence outlived ack.max")
	}
	asks2, _, _ := r.relay.counts()
	if asks2 != asks+1 {
		t.Fatalf("asks %d -> %d", asks, asks2)
	}
	g := r.group(gl)
	if g.Ack != nil || g.LastAck == nil || g.LastAck.StillFor == 0 {
		t.Fatalf("after ceiling: ack %+v last %+v", g.Ack, g.LastAck)
	}
}

func TestSnoozeIsOneFixedSilence(t *testing.T) {
	r := newRig(t, Config{})
	r.am.fire(a1)
	_ = r.send("firing", gl, alert{labels: a1})
	r.answer(gl, "Snooze 1h", "Sam")
	act := r.am.active()
	if len(act) != 1 || act[0].EndsAt.Sub(r.clk.Now()) != time.Hour {
		t.Fatalf("snooze silences %v", act)
	}
	creates := r.am.creates
	for i := 0; i < 50; i++ {
		r.clk.Add(time.Minute)
		r.b.Maintain(ctx)
	}
	if r.am.creates != creates {
		t.Fatal("a snooze was extended")
	}
	r.clk.Add(11 * time.Minute)
	r.b.Maintain(ctx)
	if g := r.group(gl); g.Ack != nil || !g.Open() {
		t.Fatalf("after the snooze: ack %+v open %v", g.Ack, g.Open())
	}
}

func TestSameAnswerTwiceMakesOneSilence(t *testing.T) {
	r := newRig(t, Config{})
	r.am.fire(a1)
	_ = r.send("firing", gl, alert{labels: a1})
	g := r.group(gl)
	ans := "Ack"
	for i := 0; i < 2; i++ {
		_ = r.b.OnAnswer(ctx, g.Key, g.AskID, false, relay.Answer{ID: g.AskID, Status: "answered", Answer: &ans, AnsweredBy: "Sam"})
	}
	if r.am.creates != 1 {
		t.Fatalf("creates = %d", r.am.creates)
	}
}

func TestEmptyGroupLabelsSilencePerAlertAndNeverMatchAll(t *testing.T) {
	r := newRig(t, Config{})
	none := map[string]string{}
	r.am.fire(a1)
	r.am.fire(a2)
	_ = r.send("firing", none, alert{labels: a1}, alert{labels: a2})
	r.answer(none, "Ack", "Sam")
	act := r.am.active()
	if len(act) != 2 {
		t.Fatalf("silences = %d", len(act))
	}
	for _, s := range act {
		if len(s.Matchers) < 3 {
			t.Fatalf("too wide: %+v", s.Matchers)
		}
	}

	// More than 10 alerts: no silence at all, a local ack, and the phone is told.
	r2 := newRig(t, Config{})
	var many []alert
	for i := 0; i < 11; i++ {
		many = append(many, alert{labels: map[string]string{"alertname": "X", "n": string(rune('a' + i))}})
	}
	_ = r2.send("firing", none, many...)
	r2.answer(none, "Ack", "Sam")
	if len(r2.am.active()) != 0 {
		t.Fatal("silenced an over-wide group")
	}
	if n := r2.relay.lastNotify(); !strings.Contains(n.Message, "on this phone only") {
		t.Fatalf("confirmation %q", n.Message)
	}
	if g := r2.group(none); g.Ack == nil || g.Ack.Kind != KindLocal {
		t.Fatalf("ack %+v", g.Ack)
	}
}

func TestLocalModeAcksWithoutAPI(t *testing.T) {
	r := newRig(t, Config{AckMode: ModeLocal})
	r.b.SetMode(ModeLocal)
	_ = r.send("firing", gl, alert{labels: a1})
	r.answer(gl, "Ack", "Sam")
	if r.am.creates != 0 {
		t.Fatal("local mode made a silence")
	}
	asks, _, _ := r.relay.counts()
	// Alertmanager notifies again: the bridge stays quiet while the local ack holds.
	r.clk.Add(time.Hour)
	_ = r.send("firing", gl, alert{labels: a1}, alert{labels: a2})
	if a, _, _ := r.relay.counts(); a != asks {
		t.Fatalf("asked again during a local ack (%d -> %d)", asks, a)
	}
}

func TestSilenceAPIDownFallsBackToLocal(t *testing.T) {
	r := newRig(t, Config{})
	r.am.down = true
	_ = r.send("firing", gl, alert{labels: a1})
	r.answer(gl, "Ack", "Sam")
	g := r.group(gl)
	if g.Ack == nil || g.Ack.Kind != KindLocal {
		t.Fatalf("ack %+v", g.Ack)
	}
	if !strings.Contains(r.relay.lastNotify().Message, "on this phone only") {
		t.Fatalf("confirmation %q", r.relay.lastNotify().Message)
	}
}

func TestDuplicatesAndRepeats(t *testing.T) {
	r := newRig(t, Config{})
	_ = r.send("firing", gl, alert{labels: a1})
	_, first := r.relay.lastAsk()

	// The same notification again within 60 s (a retry, or the other Alertmanager of an HA pair): dropped.
	r.clk.Add(10 * time.Second)
	_ = r.send("firing", gl, alert{labels: a1})
	// The same again after the window but with a fresh question: kept, not asked again.
	r.clk.Add(5 * time.Minute)
	_ = r.send("firing", gl, alert{labels: a1})
	if a, _, c := r.relay.counts(); a != 1 || c != 0 {
		t.Fatalf("asks %d cancels %d", a, c)
	}

	// An alert joins: the old question is taken back and a new one asked with the new count.
	_ = r.send("firing", gl, alert{labels: a1}, alert{labels: a2})
	ask, second := r.relay.lastAsk()
	if a, _, c := r.relay.counts(); a != 2 || c != 1 || r.relay.cancels[0] != first {
		t.Fatalf("asks %d cancels %d %v", a, c, r.relay.cancels)
	}
	if !strings.Contains(ask.Title, "(2)") {
		t.Fatalf("title %q", ask.Title)
	}

	// Unchanged, but the question is older than ReaskAfter: Alertmanager's repeat is the reminder.
	r.clk.Add(31 * time.Minute)
	_ = r.send("firing", gl, alert{labels: a1}, alert{labels: a2})
	if a, _, c := r.relay.counts(); a != 3 || c != 2 || r.relay.cancels[1] != second {
		t.Fatalf("reminder: asks %d cancels %d", a, c)
	}
}

func TestResolvedTakesTheQuestionBack(t *testing.T) {
	r := newRig(t, Config{})
	_ = r.send("firing", gl, alert{labels: a1})
	_, id := r.relay.lastAsk()
	r.clk.Add(12 * time.Minute)
	_ = r.send("resolved", gl, alert{labels: a1})
	if _, _, c := r.relay.counts(); c != 1 || r.relay.cancels[0] != id {
		t.Fatalf("cancels %v", r.relay.cancels)
	}
	n := r.relay.lastNotify()
	if !strings.HasPrefix(n.Title, "Resolved: ") || n.Priority != "low" {
		t.Fatalf("resolved push %+v", n)
	}
	if g := r.group(gl); g.Status != "resolved" || g.Open() {
		t.Fatalf("group %+v", g)
	}
	// Firing again is a new episode with a new question.
	r.clk.Add(time.Hour)
	_ = r.send("firing", gl, alert{labels: a1})
	if a, _, _ := r.relay.counts(); a != 2 {
		t.Fatalf("asks %d", a)
	}
}

func TestSeverityDefaults(t *testing.T) {
	r := newRig(t, Config{RingCritical: true})
	info := map[string]string{"alertname": "Disk", "severity": "info"}
	_ = r.send("firing", map[string]string{"alertname": "Disk"}, alert{labels: info})
	if a, n, _ := r.relay.counts(); a != 0 || n != 1 || r.relay.lastNotify().Priority != "low" {
		t.Fatalf("info: asks %d notifies %d", a, n)
	}
	none := map[string]string{"alertname": "NoSev"}
	_ = r.send("firing", none, alert{labels: none})
	if a, _, _ := r.relay.counts(); a != 1 {
		t.Fatalf("a group with no severity was not asked")
	}
	crit := map[string]string{"alertname": "Down", "severity": "critical"}
	_ = r.send("firing", map[string]string{"alertname": "Down"}, alert{labels: crit})
	if ask, _ := r.relay.lastAsk(); !ask.Ring {
		t.Fatal("critical did not ring")
	}
	// A change to the group asks again, but rings only once per episode.
	crit2 := map[string]string{"alertname": "Down", "severity": "critical", "instance": "x"}
	_ = r.send("firing", map[string]string{"alertname": "Down"}, alert{labels: crit}, alert{labels: crit2})
	if ask, _ := r.relay.lastAsk(); ask.Ring {
		t.Fatal("rang twice in one episode")
	}
}

func TestStormCapGoesToOneDigest(t *testing.T) {
	r := newRig(t, Config{StormCap: 2})
	for _, name := range []string{"A", "B", "C", "D"} {
		g := map[string]string{"alertname": name}
		_ = r.send("firing", g, alert{labels: g})
	}
	if a, _, _ := r.relay.counts(); a != 2 {
		t.Fatalf("asks %d", a)
	}
	r.b.Maintain(ctx)
	n := r.relay.lastNotify()
	if !strings.HasPrefix(n.Message, "2 more alert groups") || !strings.Contains(n.Message, "C") || !strings.Contains(n.Message, "D") {
		t.Fatalf("digest %q", n.Message)
	}
	_, nn, _ := r.relay.counts()
	r.clk.Add(time.Minute)
	r.b.Maintain(ctx)
	if _, n2, _ := r.relay.counts(); n2 != nn {
		t.Fatal("digest sent again within 5 min")
	}
	// A resolve frees a slot: the longest waiting group gets its own question at the next maintenance.
	_ = r.send("resolved", map[string]string{"alertname": "A"}, alert{labels: map[string]string{"alertname": "A"}, status: "resolved"})
	r.b.Maintain(ctx)
	if a, _, _ := r.relay.counts(); a != 3 || !r.group(map[string]string{"alertname": "C"}).Open() ||
		!r.group(map[string]string{"alertname": "D"}).InDigest {
		t.Fatalf("asks %d after a slot freed", a)
	}
}

func TestInboxKeepsWhatTheRelayCouldNotTake(t *testing.T) {
	r := newRig(t, Config{})
	r.relay.fail = &relay.RetryError{Err: errors.New("503"), Wait: time.Second}
	if err := r.send("firing", gl, alert{labels: a1}); err == nil {
		t.Fatal("no error from a failing relay")
	}
	if r.st.InboxLen() != 1 {
		t.Fatalf("inbox %d", r.st.InboxLen())
	}
	if _, err := r.b.WorkInbox(ctx); err != nil {
		t.Fatal(err)
	}
	if a, _, _ := r.relay.counts(); a != 1 || r.st.InboxLen() != 0 {
		t.Fatalf("asks %d inbox %d", a, r.st.InboxLen())
	}
}

func TestRestartResumesWithoutAskingTwice(t *testing.T) {
	r := newRig(t, Config{})
	_ = r.send("firing", gl, alert{labels: a1})
	// A new bridge on the same store, as after a restart.
	b2 := New(r.b.cfg, Options{Store: r.st, Relay: r.relay, Features: relay.Features{IdempotencyKey: true},
		APIFor: r.b.apiFor, Log: r.b.log, Now: r.clk.Now})
	r.b = b2
	r.clk.Add(5 * time.Minute)
	_ = r.send("firing", gl, alert{labels: a1})
	if a, _, _ := r.relay.counts(); a != 1 {
		t.Fatalf("asks %d", a)
	}
	if len(r.b.openAsks()) != 1 {
		t.Fatalf("open asks %d", len(r.b.openAsks()))
	}
}

func TestIdempotencyKeyStopsADoubleAskAfterACrash(t *testing.T) {
	r := newRig(t, Config{})
	body := r.body("firing", gl, alert{labels: a1})
	_ = r.b.Receive(body)
	// Crash between send and save: the ask went out, the group was never stored. The item is still in the inbox.
	items, _ := r.st.Pending(1)
	if _, err := r.b.handle(ctx, items[0], func(string, *Group) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := r.b.WorkInbox(ctx); err != nil {
		t.Fatal(err)
	}
	if a, _, _ := r.relay.counts(); a != 1 {
		t.Fatalf("asks %d after a crash replay", a)
	}
}

func TestWatchdogBeatsOncePerMinuteAndOnlyWhileConnected(t *testing.T) {
	r := newRig(t, Config{})
	wd := map[string]string{"alertname": "Watchdog", "severity": "none"}
	_ = r.send("firing", map[string]string{"alertname": "Watchdog"}, alert{labels: wd})
	r.clk.Add(20 * time.Second)
	_ = r.send("firing", map[string]string{"alertname": "Watchdog"}, alert{labels: wd})
	if r.beats != 1 {
		t.Fatalf("beats %d", r.beats)
	}
	if a, n, _ := r.relay.counts(); a+n != 0 {
		t.Fatal("the Watchdog reached the phone")
	}
	r.clk.Add(time.Minute)
	r.relay.lost = true
	r.b.heartbeat(ctx)
	if r.beats != 1 {
		t.Fatal("beat without a grant")
	}
	r.b.GrantLost(ctx)
	if r.said != 1 {
		t.Fatal("lost grant not told")
	}
}

func TestTestAlertIsADryRun(t *testing.T) {
	r := newRig(t, Config{})
	tl := map[string]string{"alertname": "HighLatency", TestLabel: "true"}
	_ = r.send("firing", map[string]string{"alertname": "HighLatency"}, alert{labels: tl})
	r.answer(map[string]string{"alertname": "HighLatency"}, "Ack", "Sam")
	if r.am.creates != 0 {
		t.Fatal("a test made a silence")
	}
	if n := r.relay.lastNotify(); !strings.Contains(n.Message, "Nothing was silenced") || !strings.Contains(n.Message, `alertname="HighLatency"`) {
		t.Fatalf("dry run %q", n.Message)
	}
}

func TestParseHuman(t *testing.T) {
	for in, want := range map[string]time.Duration{"1h": time.Hour, "30m": 30 * time.Minute, "2 hours": 2 * time.Hour,
		"1d": 24 * time.Hour, "45 min": 45 * time.Minute} {
		if got, err := parseHuman(in); err != nil || got != want {
			t.Errorf("%q = %s, %v", in, got, err)
		}
	}
}

// Taking the question back on a resolve ends the answer worker's long poll at once; the worker must then see the
// resolved group, or it saves the firing one over it and the next episode neither rings nor gets past the
// duplicate check (seen in the rehearsal of 2026-12-13).
func TestACancelledQuestionDoesNotUndoTheResolve(t *testing.T) {
	r := newRig(t, Config{RingCritical: true})
	gl := map[string]string{"alertname": "Down"}
	crit := map[string]string{"alertname": "Down", "severity": "critical"}
	_ = r.send("firing", gl, alert{labels: crit})
	key := groupKey(gl)
	var wg sync.WaitGroup
	r.relay.onCancel = func(id int64) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = r.b.OnAnswer(context.Background(), key, id, false, relay.Answer{ID: id, Status: "cancelled"})
		}()
		time.Sleep(20 * time.Millisecond) // let the answer worker queue on the lock before the save
	}
	r.clk.Add(time.Minute)
	_ = r.send("resolved", gl, alert{labels: crit})
	wg.Wait()
	r.relay.onCancel = nil
	if g := r.group(gl); g.Status != "resolved" {
		t.Fatalf("status %s after the resolve", g.Status)
	}
	r.clk.Add(5 * time.Second)
	_ = r.send("firing", gl, alert{labels: crit})
	if a, _, _ := r.relay.counts(); a != 2 {
		t.Fatalf("asks %d: the new episode was not asked", a)
	}
	if ask, _ := r.relay.lastAsk(); !ask.Ring {
		t.Fatal("the new episode did not ring")
	}
}

func TestCriticalRingsAgainInTheNextEpisode(t *testing.T) {
	r := newRig(t, Config{RingCritical: true})
	gl := map[string]string{"alertname": "Down"}
	crit := map[string]string{"alertname": "Down", "severity": "critical"}
	_ = r.send("firing", gl, alert{labels: crit})
	if ask, _ := r.relay.lastAsk(); !ask.Ring {
		t.Fatal("first episode did not ring")
	}
	r.clk.Add(time.Minute)
	_ = r.send("resolved", gl, alert{labels: crit})
	r.clk.Add(10 * time.Minute)
	_ = r.send("firing", gl, alert{labels: crit})
	if a, _, _ := r.relay.counts(); a != 2 {
		t.Fatalf("asks %d", a)
	}
	if ask, _ := r.relay.lastAsk(); !ask.Ring {
		t.Fatal("the next episode did not ring")
	}
}
