package bridge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/anypush/anypush-alertmanager/internal/relay"
	"github.com/anypush/anypush-alertmanager/internal/render"
	"github.com/anypush/anypush-alertmanager/internal/silence"
)

// Long polls at a time; the other open questions are read every slowPoll without waiting.
const (
	maxLongPolls = 8
	slowPoll     = 30 * time.Second
	longWait     = 50 * time.Second
)

type openAsk struct {
	group string
	id    int64
	agent bool
	at    time.Time
}

func (b *Bridge) openAsks() []openAsk {
	var out []openAsk
	for _, g := range b.sortedGroups() {
		if g.Open() {
			out = append(out, openAsk{group: g.Key, id: g.AskID, at: g.AskAt})
		}
		if g.Agent != nil && g.Agent.AskID > 0 {
			out = append(out, openAsk{group: g.Key, id: g.Agent.AskID, agent: true, at: g.Agent.AskAt})
		}
	}
	// Newest first: the question someone is looking at now gets the long poll.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].at.After(out[j-1].at); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func (b *Bridge) runAnswers(ctx context.Context) {
	lastSlow := map[int64]time.Time{}
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		if b.relay.GrantValid() {
			open := b.openAsks()
			b.m.Open.Set(float64(len(open)))
			long := 0
			for _, oa := range open {
				b.pollMu.Lock()
				running := b.polling[oa.id]
				n := len(b.polling)
				b.pollMu.Unlock()
				if running {
					long++
					continue
				}
				if long < maxLongPolls && n < maxLongPolls {
					long++
					b.pollMu.Lock()
					b.polling[oa.id] = true
					b.pollMu.Unlock()
					go b.longPoll(ctx, oa)
					continue
				}
				if time.Since(lastSlow[oa.id]) >= slowPoll {
					lastSlow[oa.id] = time.Now()
					b.pollOnce(ctx, oa, 0)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (b *Bridge) longPoll(ctx context.Context, oa openAsk) {
	defer func() {
		b.pollMu.Lock()
		delete(b.polling, oa.id)
		b.pollMu.Unlock()
	}()
	for ctx.Err() == nil {
		done, err := b.pollOnce(ctx, oa, longWait)
		if done {
			return
		}
		if err != nil {
			var re *relay.RetryError
			wait := 5 * time.Second
			if errors.As(err, &re) && re.Wait > 0 {
				wait = re.Wait
			}
			if errors.Is(err, relay.ErrGrantLost) {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
		if !b.stillOpen(oa) {
			return
		}
	}
}

func (b *Bridge) stillOpen(oa openAsk) bool {
	g := &Group{}
	found, err := b.st.GetGroup(oa.group, g)
	if err != nil || !found {
		return false
	}
	if oa.agent {
		return g.Agent != nil && g.Agent.AskID == oa.id
	}
	return g.AskID == oa.id
}

// pollOnce reads one answer; done is true when the question is no longer waiting.
func (b *Bridge) pollOnce(ctx context.Context, oa openAsk, wait time.Duration) (bool, error) {
	ans, err := b.relay.GetAnswer(ctx, oa.id, wait)
	if err != nil {
		if isToolErr(err) {
			// The relay no longer knows the question: let it go.
			b.log.Warn("a question is gone", "ask", oa.id, "err", err)
			b.forget(oa)
			return true, nil
		}
		b.m.RelayErrors.Inc("get_answer")
		return false, err
	}
	if ans.Status == "waiting" {
		return false, nil
	}
	if err := b.OnAnswer(ctx, oa.group, oa.id, oa.agent, ans); err != nil {
		b.log.Warn("acting on an answer failed; will try again", "ask", oa.id, "err", err)
		return false, err
	}
	return true, nil
}

func (b *Bridge) forget(oa openAsk) {
	b.mu.Lock()
	defer b.mu.Unlock()
	g := &Group{}
	if found, err := b.st.GetGroup(oa.group, g); err != nil || !found {
		return
	}
	if oa.agent && g.Agent != nil && g.Agent.AskID == oa.id {
		g.Agent.AskID = 0
	} else if g.AskID == oa.id {
		g.AskID = 0
	}
	_ = b.st.PutGroup(g.Key, g)
}

// OnAnswer acts on an answer to one of the bridge's questions.
func (b *Bridge) OnAnswer(ctx context.Context, groupKey string, askID int64, agent bool, ans relay.Answer) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	g := &Group{}
	found, err := b.st.GetGroup(groupKey, g)
	if err != nil || !found {
		return err
	}
	if agent {
		return b.onAgentAnswer(ctx, g, askID, ans)
	}
	if g.AskID != askID {
		return nil // an old question; a newer one replaced it
	}
	now := b.now()
	who := strings.TrimSpace(ans.AnsweredBy)
	if who == "" {
		who = "someone"
	}
	switch ans.Status {
	case "answered":
	case "expired":
		g.AskID = 0
		b.m.Outcomes.Inc("expired")
		return b.st.PutGroup(g.Key, g)
	default: // cancelled, or a state this bridge does not know
		g.AskID = 0
		return b.st.PutGroup(g.Key, g)
	}
	text := strings.TrimSpace(ans.Text())
	g.AskID = 0
	if IsTest(g) {
		return b.testAnswer(ctx, g, who, text, now)
	}
	b.m.TimeToAnswer.Observe(now.Sub(g.AskAt).Seconds(), sevLabel(g.Msg.Severity()))
	switch kind, d := b.choiceKind(text); kind {
	case KindAck:
		b.m.Answers.Inc("ack")
		if err := b.doAck(ctx, g, who, KindAck, 0, askID, now); err != nil {
			g.AskID = askID
			return err
		}
	case KindSnooze:
		b.m.Answers.Inc("snooze")
		if err := b.doAck(ctx, g, who, KindSnooze, d, askID, now); err != nil {
			g.AskID = askID
			return err
		}
	default:
		b.m.Answers.Inc("instruction")
		if err := b.startAgent(ctx, g, who, text, askID, now); err != nil {
			g.AskID = askID
			return err
		}
	}
	return b.st.PutGroup(g.Key, g)
}

// choiceKind reads a choice: "Ack…" acks, "Snooze <duration>" snoozes, anything else is an instruction.
func (b *Bridge) choiceKind(text string) (string, time.Duration) {
	low := strings.ToLower(text)
	isChoice := false
	for _, c := range b.allChoices() {
		if strings.EqualFold(c, text) {
			isChoice = true
		}
	}
	if !isChoice {
		return "", 0
	}
	switch {
	case strings.HasPrefix(low, "ack"):
		return KindAck, 0
	case strings.HasPrefix(low, "snooze"):
		d, err := parseHuman(strings.TrimSpace(text[len("snooze"):]))
		if err != nil || d <= 0 {
			d = time.Hour
		}
		return KindSnooze, d
	}
	return "", 0
}

func (b *Bridge) allChoices() []string {
	out := append([]string(nil), b.cfg.Choices...)
	for _, p := range b.cfg.Profiles {
		out = append(out, p.Choices...)
	}
	return out
}

// parseHuman reads "1h", "30m", "1 h", "2 hours", "1d".
func parseHuman(s string) (time.Duration, error) {
	s = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(s), " ", ""))
	for _, suf := range []struct{ word, unit string }{{"hours", "h"}, {"hour", "h"}, {"hrs", "h"}, {"minutes", "m"},
		{"minute", "m"}, {"mins", "m"}, {"min", "m"}, {"days", "d"}, {"day", "d"}} {
		if strings.HasSuffix(s, suf.word) {
			s = strings.TrimSuffix(s, suf.word) + suf.unit
			break
		}
	}
	if strings.HasSuffix(s, "d") {
		var n int
		if _, err := fmt.Sscanf(s, "%dd", &n); err != nil {
			return 0, err
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	return time.ParseDuration(s)
}

// doAck makes the answer hold: silences in silence mode, the bridge's own memory in local mode.
func (b *Bridge) doAck(ctx context.Context, g *Group, who, kind string, d time.Duration, askID int64, now time.Time) error {
	if g.Ack != nil {
		return nil // the same answer twice makes one silence
	}
	a := &Ack{Kind: kind, By: who, At: now, AskID: askID}
	if kind == KindSnooze {
		a.Until = now.Add(d)
	} else {
		a.Until = now.Add(b.cfg.AckMax)
	}
	reason := ""
	if b.mode == ModeSilence {
		sets, why := matcherSets(g)
		if sets == nil {
			reason = why
		} else if api, err := b.apiFor(g); err != nil {
			reason = err.Error()
		} else {
			ends := now.Add(b.cfg.AckSlice)
			if kind == KindSnooze {
				ends = a.Until
			}
			if ends.After(a.Until) {
				ends = a.Until
			}
			for _, ms := range sets {
				id, err := api.Create(ctx, silence.Silence{Matchers: ms, StartsAt: now, EndsAt: ends,
					CreatedBy: who + " via anypush", Comment: fmt.Sprintf("%s from anypush (question %d). %s",
						strings.ToUpper(kind), askID, b.silenceNote(kind))})
				if err != nil {
					for _, done := range a.Silences {
						_ = api.Expire(ctx, done)
					}
					a.Silences = nil
					reason = "the silence could not be made: " + err.Error()
					b.m.RelayErrors.Inc("silence")
					break
				}
				a.Silences = append(a.Silences, id)
			}
			if reason == "" {
				a.Matchers, a.EndsAt, a.Grafana = sets, ends, g.Source == "grafana"
				b.m.Silences.Inc("created")
			}
		}
	} else {
		reason = "this bridge acks on its own (ack mode local)"
	}
	if reason != "" {
		b.log.Warn("acking without a silence", "group", g.Key, "reason", reason)
		a.Kind, a.Silences, a.Matchers = KindLocal, nil, nil
		if kind == KindSnooze {
			a.Kind = KindSnooze // a local snooze: the bridge stops asking until it ends
		}
	}
	g.Ack = a
	text := confirmText(a, kind, d, b.cfg.AckMax, reason)
	if a.Grafana {
		text = strings.Replace(text, "in Alertmanager", "in Grafana", 1)
	}
	_, err := b.relay.SendNotify(ctx, relay.Notify{Message: text, Title: render.Clip(ackWords(a)+": "+render.Title(g.Msg), render.MaxTitle),
		Priority: "low", IdempotencyKey: idem(g.Key, "ack", fmt.Sprint(askID))}, b.features)
	if err != nil {
		// The silence holds; the confirmation is not worth undoing it for.
		b.log.Warn("the ack confirmation did not go out", "err", err)
	}
	b.log.Info("acked", "group", g.Key, "kind", a.Kind, "by", who, "silences", len(a.Silences))
	return nil
}

func (b *Bridge) silenceNote(kind string) string {
	if kind == KindSnooze {
		return "Ends at its end time."
	}
	return fmt.Sprintf("Extended while the alert fires, at most %s; it ends by itself when the alert resolves or the bridge stops.", render.Duration(b.cfg.AckMax))
}

func confirmText(a *Ack, kind string, d, max time.Duration, reason string) string {
	switch {
	case reason != "" && kind == KindSnooze:
		return fmt.Sprintf("Snoozed for %s by %s, on this phone only: %s. Other receivers still notify.", render.Duration(d), a.By, reason)
	case reason != "":
		return fmt.Sprintf("Acked by %s, on this phone only: %s. The bridge stops asking until it resolves (at most %s).", a.By, reason, render.Duration(max))
	case kind == KindSnooze:
		return fmt.Sprintf("Snoozed for %s by %s. Silenced in Alertmanager until then.", render.Duration(d), a.By)
	}
	return fmt.Sprintf("Acked by %s. Silenced in Alertmanager while it fires, at most %s.", a.By, render.Duration(max))
}

// matcherSets is what an ack silences: the group's labels; with none (group_by: []) one set per firing alert, at
// most 10. Never a set that could match everything.
func matcherSets(g *Group) ([][]silence.Matcher, string) {
	if ms := silence.Equal(g.Msg.GroupLabels); len(ms) > 0 {
		return [][]silence.Matcher{ms}, ""
	}
	firing := g.Msg.Firing()
	if len(firing) == 0 || len(firing) > 10 || g.Msg.TruncatedAlerts > 0 {
		return nil, "the group has no labels of its own and is too wide to silence safely"
	}
	var sets [][]silence.Matcher
	for _, a := range firing {
		ms := silence.Equal(a.Labels)
		if len(ms) == 0 {
			return nil, "an alert has no labels to silence it by"
		}
		sets = append(sets, ms)
	}
	return sets, ""
}

// ackStillHolds says whether the group's ack still covers a new notification. A silence someone expired by hand
// no longer does.
func (b *Bridge) ackStillHolds(ctx context.Context, g *Group) bool {
	a := g.Ack
	now := b.now()
	if a.Kind == KindSnooze && !now.Before(a.Until) {
		return false
	}
	if len(a.Silences) == 0 {
		return now.Before(a.Until)
	}
	api, err := b.apiFor(g)
	if err != nil {
		return now.Before(a.EndsAt)
	}
	for _, id := range a.Silences {
		s, err := api.Get(ctx, id)
		if err != nil {
			return now.Before(a.EndsAt)
		}
		if s.Status != nil && s.Status.State == "expired" {
			return false
		}
	}
	return true
}

// TestLabel marks the sample alert of the test command: its answer is a dry run.
const TestLabel = "anypush_test"

// IsTest says whether a group is the test command's sample.
func IsTest(g *Group) bool { return g.Msg != nil && g.Msg.CommonLabels[TestLabel] == "true" }

// testAnswer says what a real answer would have done, and ends the sample group.
func (b *Bridge) testAnswer(ctx context.Context, g *Group, who, text string, now time.Time) error {
	var say string
	switch kind, d := b.choiceKind(text); kind {
	case KindAck, KindSnooze:
		length := render.Duration(b.cfg.AckSlice) + " at a time while it fires, at most " + render.Duration(b.cfg.AckMax)
		if kind == KindSnooze {
			length = render.Duration(d)
		}
		sets, why := matcherSets(g)
		var ms []string
		for _, set := range sets {
			for _, m := range set {
				if m.Name != TestLabel {
					ms = append(ms, silence.Format(m))
				}
			}
		}
		if sets == nil {
			say = fmt.Sprintf("Test: %s answered %q. A real alert like this would be acked on this phone only: %s.", who, text, why)
		} else {
			say = fmt.Sprintf("Test: %s answered %q. A real alert would be silenced for %s, with %s. Nothing was silenced.",
				who, text, length, strings.Join(ms, ", "))
		}
		b.log.Info("test answer: dry run", "group", g.Key, "answer", text, "matchers", strings.Join(ms, ","))
	default:
		if b.cfg.Hook == nil {
			say = fmt.Sprintf("Test: %s wrote %q. No agent is set up, so a real alert would not pass it on.", who, text)
		} else {
			say = fmt.Sprintf("Test: %s wrote %q. A real alert would send this to the agent.", who, text)
		}
	}
	if _, err := b.relay.SendNotify(ctx, relay.Notify{Message: say, Title: "Test answer received", Priority: "low"}, b.features); err != nil {
		return err
	}
	g.Status, g.ResolvedAt = "resolved", now
	return b.st.PutGroup(g.Key, g)
}
