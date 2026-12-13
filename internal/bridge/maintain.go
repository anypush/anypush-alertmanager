package bridge

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/anypush/anypush-alertmanager/internal/relay"
	"github.com/anypush/anypush-alertmanager/internal/render"
	"github.com/anypush/anypush-alertmanager/internal/silence"
)

const maintainEvery = 30 * time.Second

func (b *Bridge) runMaintain(ctx context.Context) {
	t := time.NewTicker(maintainEvery)
	defer t.Stop()
	for {
		if b.relay.GrantValid() {
			b.Maintain(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Maintain keeps the acks: it extends a silence while its alert fires, ends it at the ceiling, notices a resolve
// that a silence muted, ends snoozes, sends the storm digest and prunes old groups.
func (b *Bridge) Maintain(ctx context.Context) {
	now := b.now()
	silences := 0
	var waiting []*Group
	for _, snap := range b.sortedGroups() {
		if ctx.Err() != nil {
			return
		}
		switch {
		case snap.Status == "resolved" && now.Sub(snap.ResolvedAt) > 24*time.Hour,
			snap.Status != "resolved" && now.Sub(snap.Updated) > 7*24*time.Hour && snap.Ack == nil && !snap.Open():
			b.mu.Lock()
			_ = b.st.DeleteGroup(snap.Key)
			b.mu.Unlock()
			continue
		}
		if snap.InDigest {
			waiting = append(waiting, snap)
		}
		if snap.Ack == nil {
			continue
		}
		silences += len(snap.Ack.Silences)
		b.keepAck(ctx, snap.Key, now)
	}
	b.m.SilencesOwned.Set(float64(silences))
	// Groups that waited in the digest get a question of their own as slots free up, the longest waiting first.
	sort.SliceStable(waiting, func(i, j int) bool { return waiting[i].Updated.Before(waiting[j].Updated) })
	digest := len(waiting)
	for _, snap := range waiting {
		if ctx.Err() != nil || !b.promote(ctx, snap.Key, now) {
			break
		}
		digest--
	}
	b.sendDigest(ctx, digest, now)
}

// promote asks a group that waited in the digest, when there is room under the storm cap. It reports whether the
// group left the digest.
func (b *Bridge) promote(ctx context.Context, key string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	g := &Group{}
	if found, err := b.st.GetGroup(key, g); err != nil || !found || !g.InDigest || g.Status != "firing" || g.Msg == nil {
		return found && err == nil && !g.InDigest
	}
	if b.openCount(key) >= b.cfg.StormCap {
		return false
	}
	g.InDigest = false
	if err := b.ask(ctx, g, now); err != nil {
		b.log.Warn("could not ask a group from the digest", "group", key, "err", err)
		g.InDigest = true
		_ = b.st.PutGroup(g.Key, g)
		return false
	}
	_ = b.st.PutGroup(g.Key, g)
	return !g.InDigest
}

func (b *Bridge) keepAck(ctx context.Context, key string, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	g := &Group{}
	if found, err := b.st.GetGroup(key, g); err != nil || !found || g.Ack == nil || g.Status != "firing" {
		return
	}
	a := g.Ack
	save := func() { _ = b.st.PutGroup(g.Key, g) }
	if len(a.Silences) == 0 {
		// A local ack or snooze: it ends at its time. Alertmanager still notifies, and the bridge stays quiet.
		if !now.Before(a.Until) {
			b.endAck(g, a.Kind == KindAck || a.Kind == KindLocal)
			b.askAgain(ctx, g, now)
			save()
		}
		return
	}
	api, err := b.apiFor(g)
	if err != nil {
		return
	}
	// Does anything it silences still fire?
	firing, known := false, true
	for _, ms := range a.Matchers {
		alerts, err := api.Alerts(ctx, ms)
		if err != nil {
			known = false
			break
		}
		for _, al := range alerts {
			if al.Status.State == "active" || al.Status.State == "suppressed" {
				firing = true
			}
		}
	}
	if !known {
		return // the API does not answer: the slice runs out by itself, which is the safe way
	}
	if !firing {
		// A silenced alert's resolved notification never comes: this is how the bridge learns of it.
		if err := b.resolve(ctx, g, now); err != nil {
			b.log.Warn("could not finish a resolved group", "group", g.Key, "err", err)
			return
		}
		b.m.Silences.Inc("expired_resolved")
		save()
		return
	}
	// Someone expired it by hand: the ack is over.
	stored := make([]*silence.Silence, len(a.Silences))
	for i, id := range a.Silences {
		s, err := api.Get(ctx, id)
		if err != nil {
			return // try again at the next round; the slice runs out by itself meanwhile
		}
		if s.Status != nil && s.Status.State == "expired" {
			// At the ceiling it ran its full length; before its end someone expired it by hand; after its end
			// and before the ceiling the bridge missed the extension (it was down): either way, ask again.
			ceiling := !now.Before(a.Until)
			b.log.Info("an ack's silence has ended", "group", g.Key, "silence", id, "ceiling", ceiling,
				"by_hand", now.Before(a.EndsAt))
			b.endAck(g, ceiling)
			b.askAgain(ctx, g, now)
			save()
			return
		}
		stored[i] = s
	}
	if a.Kind == KindSnooze {
		if !now.Before(a.Until) {
			b.endAck(g, false)
			b.askAgain(ctx, g, now)
			save()
		}
		return
	}
	if !now.Before(a.Until) && !now.Before(a.EndsAt) {
		// The ceiling: the silence has ended while the alert fires. Alertmanager notifies again only at its
		// repeat interval, so the bridge asks now; the question says how long it has fired.
		b.endAck(g, true)
		b.askAgain(ctx, g, now)
		save()
		return
	}
	if a.EndsAt.Sub(now) > b.cfg.AckSlice/3 || !a.EndsAt.Before(a.Until) {
		return
	}
	ends := now.Add(b.cfg.AckSlice)
	if ends.After(a.Until) {
		ends = a.Until
	}
	for i, id := range a.Silences {
		// Alertmanager keeps the id only when the matchers and startsAt come back exactly as stored.
		s := *stored[i]
		s.ID, s.EndsAt, s.Status = id, ends, nil
		nid, err := api.Create(ctx, s)
		if err != nil {
			b.log.Warn("could not extend an ack's silence; it ends by itself", "group", g.Key, "err", err)
			b.m.RelayErrors.Inc("silence")
			return
		}
		a.Silences[i] = nid
	}
	a.EndsAt = ends
	b.m.Silences.Inc("extended")
	save()
}

// endAck ends the ack in force; ceiling says it ran its full length while the alert still fired.
func (b *Bridge) endAck(g *Group, ceiling bool) {
	a := g.Ack
	if ceiling {
		a.StillFor = b.now().Sub(g.FiringSince)
	}
	g.LastAck, g.Ack = a, nil
}

// askAgain asks about a group whose ack ended while it still fires.
func (b *Bridge) askAgain(ctx context.Context, g *Group, now time.Time) {
	if g.Msg == nil {
		return
	}
	if err := b.ask(ctx, g, now); err != nil {
		// The next notification from Alertmanager asks instead.
		b.log.Warn("could not ask again after an ack ended", "group", g.Key, "err", err)
	}
}

// scheduleDigest makes the next maintenance send the digest. The caller holds b.mu.
func (b *Bridge) scheduleDigest() { b.digestAt = time.Time{} }

// sendDigest sends one message for the groups beyond the storm cap, at most every 5 minutes.
func (b *Bridge) sendDigest(ctx context.Context, n int, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n == 0 {
		if b.digestID != 0 {
			b.digestID = 0
		}
		return
	}
	if !b.digestAt.IsZero() && now.Sub(b.digestAt) < 5*time.Minute {
		return
	}
	var names []string
	for _, g := range b.sortedGroups() {
		if g.InDigest && g.Msg != nil {
			names = append(names, render.Title(g.Msg))
		}
	}
	if len(names) > 15 {
		names = append(names[:15], fmt.Sprintf("and %d more", len(names)-15))
	}
	text := fmt.Sprintf("%d more alert groups fire without a question of their own (more than %d are open):\n%s",
		n, b.cfg.StormCap, strings.Join(names, "\n"))
	sent, err := b.relay.SendNotify(ctx, relay.Notify{Message: render.ClipLines(text, render.MaxMessage),
		Title: fmt.Sprintf("%d more alerts", n), Priority: "normal",
		IdempotencyKey: idem("digest", now.Truncate(5*time.Minute).Format(time.RFC3339))}, b.features)
	if err != nil {
		b.log.Warn("the digest did not go out", "err", err)
		return
	}
	b.digestAt, b.digestID = now, sent.ID
	b.m.Asks.Inc("other", "digest_sent")
}
