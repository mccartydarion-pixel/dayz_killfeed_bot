//go:build integration

package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Phase 2.1, section 9: the announcements that follow an event Autopilot created, driven through
// the real announcer and the real completion publisher. Discord is a transport inside this
// process: nothing leaves it.

// s9Transport answers every Discord request of the announcer here and counts the posts.
type s9Transport struct {
	mu    sync.Mutex
	posts []string // one "METHOD path" per request
}

func (tr *s9Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
		_ = req.Body.Close()
	}
	tr.mu.Lock()
	tr.posts = append(tr.posts, req.Method+" "+req.URL.Path)
	n := len(tr.posts)
	tr.mu.Unlock()
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": []string{"application/json"}},
		Body:   io.NopCloser(strings.NewReader(fmt.Sprintf(`{"id":"9100000000000%05d"}`, n))), Request: req}, nil
}

// cards is how many messages were posted in a channel so far.
func (tr *s9Transport) cards(channelID string) int {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	n := 0
	for _, p := range tr.posts {
		if p == "POST /api/v"+discordgo.APIVersion+"/channels/"+channelID+"/messages" {
			n++
		}
	}
	return n
}

func (tr *s9Transport) requests() int { tr.mu.Lock(); defer tr.mu.Unlock(); return len(tr.posts) }

type s9Routes struct{ channel string }

func (r s9Routes) Resolve(_ context.Context, _, _ int64, key string) (string, bool, error) {
	if key != "EVENTS" {
		return "", false, nil
	}
	return r.channel, true, nil
}

// s9Announcer gives the world the real completion publisher over the in-process Discord, routed
// to the events channel of this world's own guild.
func (w *ph16World) s9Announcer() (*discord.LiveCompletionPublisher, *s9Transport) {
	w.t.Helper()
	s, err := discordgo.New("Bot fixture")
	if err != nil {
		w.t.Fatal(err)
	}
	tr := &s9Transport{}
	s.Client = &http.Client{Transport: tr}
	pub := discord.NewLiveCompletionPublisher(discord.NewCompletionAnnouncementService(repository.NewAnnouncementRepository(w.a.DB.Pool)),
		discord.NewSessionAPI(s), nil, nil, nil, w.a.Events, nil, nil, nil, "")
	guild, server := w.guildID, w.serverID
	pub.SetRouting(s9Routes{channel: apEventsChannel}, func(context.Context) ([]discord.GuildServers, error) {
		return []discord.GuildServers{{GuildRowID: guild, ServerIDs: []int64{server}}}, nil
	})
	w.a.CompletionPublisher = pub
	return pub, tr
}

// s9Worker is a second bot process with the same announcer attached.
func (w *ph16World) s9Worker() *App {
	b := w.worker()
	b.CompletionPublisher = w.a.CompletionPublisher
	return b
}

// s9GuardCompletions attaches Autopilot's question to the completion publisher, as the bot does
// when it starts.
func (w *ph16World) s9GuardCompletions() {
	w.a.CompletionPublisher.SetEventGate(w.a.autopilotResultsCardAllowed)
}

// s9Stops are the conditions under which Autopilot may not act, each with its undo.
func s9Stops(w *ph16World) []struct {
	name     string
	do, undo func()
} {
	ctx := context.Background()
	return []struct {
		name     string
		do, undo func()
	}{
		{"pause", func() { w.pause(false) }, func() { w.pause(true) }},
		{"emergency stop", func() { _, _ = w.a.Autopilot.SetGlobalStop(ctx, true, "fixture", "tester", w.clock()) },
			func() { _, _ = w.a.Autopilot.SetGlobalStop(ctx, false, "", "tester", w.clock()) }},
		{"feature switched off", func() { w.a.Config.AutopilotEnabled = false }, func() { w.a.Config.AutopilotEnabled = true }},
		{"service paused for billing", func() {
			w.a.autopilotHooks.billingPaused = func(context.Context, repository.AutopilotTarget) (bool, error) { return true, nil }
		}, func() { w.a.autopilotHooks.billingPaused = nil }},
		{"installation suspended", func() { ap2Status(repository.InstallationSuspended)(w) }, func() { ap2Status(repository.InstallationReady)(w) }},
		{"Observe", func() { w.mode("OBSERVE") }, func() { w.mode("AUTOPILOT") }},
		{"Off", func() { w.mode("OFF") }, func() { w.mode("AUTOPILOT") }},
	}
}

func (w *ph16World) s9StaffEvent(name, status string) int64 {
	w.t.Helper()
	starts, ends := w.clock(), w.clock().Add(time.Hour)
	id, err := w.a.Events.CreateOwnerEvent(context.Background(), w.guildID, repository.CompetitiveEvent{Type: "KILL_RACE", Name: name, Status: status, StartsAt: &starts, EndsAt: &ends, Config: []byte(`{}`)},
		"", true, [3]int{0, 0, 0}, "900000000000000777")
	if err != nil {
		w.t.Fatal(err)
	}
	return id
}

func (w *ph16World) s9OwnEvent() int64 {
	w.t.Helper()
	if n := w.count(`SELECT COUNT(*) FROM competitive_events WHERE guild_id=$1 AND created_by_discord_user_id LIKE 'autopilot:%'`, w.guildID); n != 1 {
		w.t.Fatalf("fixture: Autopilot must have created exactly one event, found %d", n)
	}
	return int64(w.count(`SELECT id FROM competitive_events WHERE guild_id=$1 AND created_by_discord_user_id LIKE 'autopilot:%'`, w.guildID))
}

// The start card of an event Autopilot created, through the real announcer on two workers: held
// while Autopilot may not act, posted once when it may again. A staff event's card is never held.
func TestS9StartCardIsHeldAndThenPostedOnceByTwoWorkers(t *testing.T) {
	ctx := context.Background()
	w := newPH16World(t)
	t.Cleanup(func() { _, _ = w.a.Autopilot.SetGlobalStop(ctx, false, "", "tester", time.Now()) })
	_, tr := w.s9Announcer()
	w.savePolicy(eventPolicy(true))
	w.mode("AUTOPILOT")
	w.evalAt("2026-03-13 19:05")
	own := w.s9OwnEvent()
	// The second worker is a process started for each round: it holds nothing of the first one's
	// memory, and reads every switch for itself.
	round := func() {
		w.a.publishEventAnnouncements(ctx, w.guildID, w.clock())
		w.s9Worker().publishEventAnnouncements(ctx, w.guildID, w.clock())
	}
	for i, stop := range s9Stops(w) {
		c := ap2Begin(t, w, "announcer end to end: start card, "+stop.name)
		before := tr.cards(apEventsChannel)
		stop.do()
		w.s9StaffEvent(fmt.Sprintf("Staff event %d", i), "SCHEDULED")
		round()
		round()
		// The staff card went out once; Autopilot's did not.
		pending, _ := w.a.Events.PendingEventAnnouncements(ctx, w.guildID, 10)
		ownQueued := len(pending) == 1 && pending[0].Event.ID == own
		c.observed(fmt.Sprintf("start card of event %d", own), stop.name+" after the event exists; two workers run the announcer twice",
			"cards posted=1 (the staff event's) own card queued=true", fmt.Sprintf("cards posted=%d (the staff event's) own card queued=%v", tr.cards(apEventsChannel)-before, ownQueued),
			"none: the card stays queued")
		stop.undo()
	}
	before := tr.cards(apEventsChannel)
	round()
	round()
	c := ap2Begin(t, w, "announcer end to end: start card released")
	c.observed(fmt.Sprintf("start card of event %d", own), "every stop lifted; two workers run the announcer twice, one after the other",
		"own cards=1", fmt.Sprintf("own cards=%d", tr.cards(apEventsChannel)-before), "none")
	if pending, _ := w.a.Events.PendingEventAnnouncements(ctx, w.guildID, 10); len(pending) != 0 {
		t.Fatalf("nothing is left in the queue: %+v", pending)
	}
	if tr.requests() != tr.cards(apEventsChannel) {
		t.Fatalf("every request of the announcer is a card in the events channel: %d requests, %d cards", tr.requests(), tr.cards(apEventsChannel))
	}
}

// The results card of an event Autopilot created is the last public post that follows from
// Autopilot's effect. It is posted by the completion publisher when the event has ended, on the
// scheduler's direct path and on its recovery path. Both ask Autopilot first: while Autopilot
// may not act the card is held, and it is posted once when it may again. A staff event's results
// card is never held.
func TestS9ResultsCardOfAnAutopilotEventAsksAutopilotFirst(t *testing.T) {
	ctx := context.Background()
	end := func(w *ph16World, id int64) {
		if _, err := w.a.DB.Pool.Exec(ctx, `UPDATE competitive_events SET status='ENDED', ends_at=$2 WHERE id=$1`, id, w.clock()); err != nil {
			t.Fatal(err)
		}
	}
	announced := func(w *ph16World, id int64) int {
		return w.count(`SELECT COUNT(*) FROM completion_announcements WHERE kind='EVENT' AND object_id=$1 AND status='ANNOUNCED'`, id)
	}
	w0 := newPH16World(t)
	for _, name := range func() (out []string) {
		for _, s := range s9Stops(w0) {
			out = append(out, s.name)
		}
		return
	}() {
		t.Run(name, func(t *testing.T) {
			w := newPH16World(t)
			t.Cleanup(func() { _, _ = w.a.Autopilot.SetGlobalStop(ctx, false, "", "tester", time.Now()) })
			pub, tr := w.s9Announcer()
			w.s9GuardCompletions()
			w.savePolicy(eventPolicy(true))
			w.mode("AUTOPILOT")
			w.evalAt("2026-03-13 19:05")
			own := w.s9OwnEvent()
			staff := w.s9StaffEvent("Staff event", "ACTIVE")
			var stop struct {
				name     string
				do, undo func()
			}
			for _, s := range s9Stops(w) {
				if s.name == name {
					stop = s
				}
			}
			// The event runs its hour and ends; in between the owner stops Autopilot.
			w.at("2026-03-13 19:40")
			stop.do()
			w.at("2026-03-13 20:06")
			end(w, own)
			end(w, staff)
			c := ap2Begin(t, w, "announcer end to end: results card, "+name)
			// Two workers, the direct path and the recovery path, twice.
			for i := 0; i < 2; i++ {
				_ = pub.PublishPendingEventCompletion(ctx, w.guildID, own)
				_ = w.s9Worker().CompletionPublisher.PublishPendingEventCompletion(ctx, w.guildID, own)
				if err := pub.RecoverPending(ctx, w.guildID); err != nil {
					t.Fatalf("recovery: %v", err)
				}
			}
			held := fmt.Sprintf("own results cards=%d staff results cards=%d", announced(w, own), announced(w, staff))
			c.observed(fmt.Sprintf("results card of event %d", own), name+" between the event's start and its end; direct and recovery paths, twice",
				"own results cards=0 staff results cards=1", held, "none: the card stays pending")
			if n := tr.cards(apEventsChannel); n != 1 {
				t.Errorf("%s: one card may be posted while Autopilot may not act (the staff event's), %d were", name, n)
			}
			stop.undo()
			for i := 0; i < 2; i++ {
				if err := pub.RecoverPending(ctx, w.guildID); err != nil {
					t.Fatalf("recovery: %v", err)
				}
				_ = pub.PublishPendingEventCompletion(ctx, w.guildID, own)
			}
			c.observed(fmt.Sprintf("results card of event %d", own), name+" lifted; recovery and direct paths, twice", "own results cards=1 posts=2",
				fmt.Sprintf("own results cards=%d posts=%d", announced(w, own), tr.cards(apEventsChannel)), "none")
		})
	}
}
