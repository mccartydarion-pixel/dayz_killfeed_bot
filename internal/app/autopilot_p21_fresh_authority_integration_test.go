//go:build integration

package app

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/autopilot"
	"github.com/yourname/dayz-killfeed/internal/featureflags"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/routing"
)

// Phase 2.1, section 9: authority that one bot process keeps in memory while another process
// changes it. Each process has its own route cache and its own feature-flag snapshot (30 s
// each in the bot); the tests give each worker its own, over the same store, as two processes
// have. What Autopilot is about to do in public must rest on what the store says now.

const s9MovedEventsChannel = "900000000000000009"

// The Events route is changed (or removed) through one worker while the other, whose route
// cache still holds the old channel, has a reminder due. The reminder goes where the route
// points now; with no route it goes nowhere.
func TestS9ReminderGoesWhereTheEventsRoutePointsNow(t *testing.T) {
	const key = "raid-reminder:weekend-raids:2026-03-13:60"
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		removed bool
	}{{"route moved to another channel", false}, {"route removed", true}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPH16World(t)
			routes := repository.NewChannelRouteRepository(w.a.DB.Pool)
			if err := routes.UpsertRoute(ctx, w.f.OrgID, w.f.InstallationID, routing.RouteEvents, apEventsChannel, false); err != nil {
				t.Fatal(err)
			}
			// The real route lookup, not the test seam.
			w.a.autopilotHooks.reminderChannel = nil
			w.a.SaaSChannelRoutes, w.a.ChannelRoutes = routes, routing.NewResolver(routes, routing.DefaultTTL)
			w.savePolicy(raidPolicy(true))
			w.mode("AUTOPILOT")
			ticking := w.worker()
			ticking.SaaSChannelRoutes, ticking.ChannelRoutes = routes, routing.NewResolver(routes, routing.DefaultTTL)
			// Something on the ticking worker resolved the route a moment ago: its cache is warm.
			if ch, found, err := ticking.ChannelRoutes.Resolve(ctx, w.guildID, w.serverID, routing.RouteEvents); err != nil || !found || ch != apEventsChannel {
				t.Fatalf("fixture: the Events route must resolve to the first channel: %q %v %v", ch, found, err)
			}
			// The owner's change is served by the other worker.
			if tc.removed {
				if err := routes.DeleteRoute(ctx, w.f.OrgID, w.f.InstallationID, routing.RouteEvents); err != nil {
					t.Fatal(err)
				}
			} else if err := routes.UpsertRoute(ctx, w.f.OrgID, w.f.InstallationID, routing.RouteEvents, s9MovedEventsChannel, false); err != nil {
				t.Fatal(err)
			}
			w.a.ChannelRoutes.InvalidateAll()
			c := ap2Begin(t, w, "route ownership on two workers: "+tc.name)
			ticking.autopilotEvaluate(ctx, w.target(), w.at("2026-03-13 17:00"))
			ticking.autopilotEvaluate(ctx, w.target(), w.at("2026-03-13 17:01"))
			old, moved := w.fake.delivered(apEventsChannel), w.fake.delivered(s9MovedEventsChannel)
			if tc.removed {
				c.row(key, "Events route removed through the other worker; this worker's route cache still holds the old channel", repository.EffectFailed, "none: nothing was sent")
				if old != 0 || moved != 0 || w.sends() != 0 {
					t.Fatalf("with the route removed nothing is sent anywhere: old channel %d, sends %d", old, w.sends())
				}
				return
			}
			c.row(key, "Events route moved through the other worker; this worker's route cache still holds the old channel", repository.EffectDone, "none")
			if old != 0 || moved != 1 {
				t.Fatalf("the reminder goes where the route points now: old channel %d, new channel %d", old, moved)
			}
			if got := w.str(`SELECT destination FROM autopilot_effects WHERE installation_id=$1 AND business_key=$2`, w.f.InstallationID, key); got != s9MovedEventsChannel {
				t.Fatalf("the destination written before the send is the route's present channel, got %q", got)
			}
		})
	}
}

// s9Flags gives the world's serving process and one ticking worker a feature-flag snapshot
// each over one store, with Autopilot made available to this installation by an override only.
func (w *ph16World) s9Flags() (store *memFlagStore, serving *featureflags.Resolver, ticking *App) {
	w.t.Helper()
	ctx := context.Background()
	store = &memFlagStore{rows: []featureflags.Override{{InstallationID: w.f.InstallationID, Flag: featureflags.Autopilot, Enabled: true}}}
	w.a.Config.AutopilotEnabled = false
	serving = featureflags.New(store, time.Hour)
	if err := serving.Refresh(ctx); err != nil {
		w.t.Fatal(err)
	}
	w.a.FeatureFlags = serving
	ticking = w.worker()
	ticking.FeatureFlags = featureflags.New(store, time.Hour)
	if err := ticking.FeatureFlags.Refresh(ctx); err != nil {
		w.t.Fatal(err)
	}
	return store, serving, ticking
}

// The platform owner takes Autopilot away from an installation (the per-installation flag) and
// the request is served by one worker. The other worker's flag snapshot still says "available".
// Its last look reads the flags again: a claimed effect is cancelled, an existing panel is not
// edited, and the card of an event Autopilot created is held.
func TestS9FlagSwitchedOffThroughTheOtherWorkerIsSeenAtTheLastLook(t *testing.T) {
	ctx := context.Background()
	off := func(w *ph16World, store *memFlagStore, serving *featureflags.Resolver) {
		store.rows[0].Enabled = false
		if err := serving.Refresh(ctx); err != nil { // the owner API refreshes its own process after the write
			t.Fatal(err)
		}
	}
	t.Run("a claimed briefing", func(t *testing.T) {
		w := newPH16World(t)
		d := w.ap2Hold()
		store, serving, _ := w.s9Flags()
		w.savePolicy(briefingPolicy(true))
		w.mode("AUTOPILOT")
		ticking := w.worker() // made after the hold, so that its requests are counted
		ticking.FeatureFlags = featureflags.New(store, time.Hour)
		if err := ticking.FeatureFlags.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		off(w, store, serving)
		c := ap2Begin(t, w, "feature flag on two workers: briefing")
		ticking.autopilotEvaluate(ctx, w.target(), w.at("2026-03-13 09:05"))
		c.row(ph16BriefingKey, "flag switched off through the other worker; this worker's flag snapshot still says available", repository.EffectCancelled, "none: nothing had left")
		if n := d.requests.Load(); n != 0 {
			t.Fatalf("nothing is sent once the flag is off: %d requests", n)
		}
	})
	t.Run("the edit of an existing panel", func(t *testing.T) {
		w := newPH16World(t)
		store, serving, _ := w.s9Flags()
		panel := w.posted()
		if _, err := w.a.Autopilot.SetMode(ctx, w.f.InstallationID, autopilot.ModeObserve, "tester", w.clock()); err != nil {
			t.Fatal(err)
		}
		ticking := w.worker()
		ticking.FeatureFlags = featureflags.New(store, time.Hour)
		if err := ticking.FeatureFlags.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		off(w, store, serving)
		c := ap2Begin(t, w, "feature flag on two workers: panel edit")
		mark := w.calls.len()
		for i := 0; i < 3; i++ {
			w.setNow(w.clock().Add(time.Minute))
			ticking.autopilotEvaluate(ctx, w.target(), w.clock())
		}
		calls := w.calls.since(mark)
		c.observed("panel:"+panel.MessageID, "mode OBSERVE with the one edit owed; flag switched off through the other worker; this worker's snapshot still says available",
			"panel edits=0 sends=0", fmt.Sprintf("panel edits=%d sends=%d", ph16Count(calls, "edit "), ph16Count(calls, "send ")), "none: the edit is held")
		if titles := w.fake.titles(panel.ChannelID); len(titles) != 1 || strings.Contains(titles[0], "Observe") {
			t.Errorf("the panel is left exactly as it was: %v", titles)
		}
	})
	t.Run("the card of an event Autopilot created", func(t *testing.T) {
		w := newPH16World(t)
		store, serving, ticking := w.s9Flags()
		w.savePolicy(eventPolicy(true))
		w.mode("AUTOPILOT")
		w.evalAt("2026-03-13 19:05")
		own := w.s9OwnEvent()
		if !ticking.autopilotAnnouncementAllowed(ctx, w.guildID, own, w.clock()) {
			t.Fatal("fixture: with the flag on the card may be posted")
		}
		off(w, store, serving)
		c := ap2Begin(t, w, "feature flag on two workers: event card")
		allowed := ticking.autopilotAnnouncementAllowed(ctx, w.guildID, own, w.clock())
		c.observed(fmt.Sprintf("start and results card of event %d", own), "flag switched off through the other worker; this worker's snapshot still says available",
			"HELD", map[bool]string{true: "ANNOUNCE", false: "HELD"}[allowed], "none: the card stays queued")
	})
}
