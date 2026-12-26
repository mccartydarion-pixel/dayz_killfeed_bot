package discord

// Phase 2.2, section 4: a PvE card is a member of the batch its death was read in from the moment
// the PVE_FEED claims the death. This file compiles against the audited build (9c9841b9), where
// its test fails; the rest of the section's fixtures are in p22_accounting_test.go.

import (
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/killfeed"
)

const p22Server = int64(61)

// p22Tracker replaces the process's batch tracker with an empty one and collects its reports.
func p22Tracker(t *testing.T) (*killfeed.BatchTracker, func() []killfeed.BatchReport) {
	t.Helper()
	tracker := killfeed.NewBatchTracker()
	var mu sync.Mutex
	var got []killfeed.BatchReport
	tracker.SetSink(func(r killfeed.BatchReport) { mu.Lock(); got = append(got, r); mu.Unlock() })
	old := killfeed.Batches
	killfeed.Batches = tracker
	t.Cleanup(func() { killfeed.Batches = old })
	return tracker, func() []killfeed.BatchReport {
		mu.Lock()
		defer mu.Unlock()
		return append([]killfeed.BatchReport(nil), got...)
	}
}

// p22Timing is the timing of an event of the read at readAt. gameClock false: the server's clock
// is not known, so the line has no game time (LoggedAt stays zero - it is never made up).
func p22Timing(readAt time.Time, gameClock bool) killfeed.FeedTiming {
	t := killfeed.FeedTiming{ServerID: p22Server, ReadAt: readAt, ParsedAt: readAt.Add(time.Millisecond)}
	if gameClock {
		t.LoggedAt = readAt.Add(-3 * time.Second)
	}
	return t
}

// p22Texts is how often Discord accepted a card whose text contains each of names, in channel.
func p22Texts(d *p21Discord, channel string, names ...string) map[string]int {
	_, msgs := d.log()
	out := map[string]int{}
	for _, m := range msgs {
		if m.Channel != channel {
			continue
		}
		for _, e := range m.Embeds {
			for _, n := range names {
				if strings.Contains(e.Description, n) {
					out[n]++
				}
			}
		}
	}
	return out
}

// p22PveNotice is a PvE death of the read at readAt. The timing is set by name so that this file
// compiles against the audited build, whose notice carries none.
func p22PveNotice(cause killfeed.DeathCause, name string, timing killfeed.FeedTiming) killfeed.PveDeathNotice {
	n := killfeed.PveDeathNotice{Cause: cause, Name: name}
	if f := reflect.ValueOf(&n).Elem().FieldByName("Timing"); f.IsValid() {
		f.Set(reflect.ValueOf(timing))
	}
	return n
}

func p22Pve(t *testing.T, feed *RotatingFeed, channel string) *PveFeedPublisher {
	t.Helper()
	res := newKeyedResolver()
	res.set(7, p22Server, "PVE_FEED", channel)
	pve := NewPveFeedPublisher(&fakeHitSender{fail: map[string]error{}}, res, 7, p22Server)
	pve.SetFeed(feed)
	pve.tick(false) // as Run does at its start: the route is there
	return pve
}

// A PvE death is claimed on the persistence goroutine and its card is sent up to a tick later.
// The batch of its read is sealed in between. The card is a member of that batch from the claim:
// the batch is not reported - as complete, or as having no cards - while the card is still in the
// PvE queue, and it is reported delivered once Discord holds the card.
//
// On the audited build the PvE card carried no timing and was never a member of anything: the
// batch was reported at once, complete, with no cards.
func TestP22PveCardIsAMemberOfItsBatchBeforeItIsPublished(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	tracker, reports := p22Tracker(t)
	d := newP21Discord(t)
	ch := d.channel(t, "p22-pve-member")
	feed := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	feed.SetRoute("DEATH_FEED")
	pve := p22Pve(t, feed, ch)

	readAt := time.Now()
	if !pve.PublishPveDeath(p22PveNotice(killfeed.DeathCauseSuicide, "Walker", p22Timing(readAt, true))) {
		t.Fatal("setup: the PvE feed did not claim the death")
	}
	tracker.BatchFinished(p22Server, readAt, 1) // the engine has handed over the read's one event

	if got := reports(); len(got) != 0 {
		t.Fatalf("FALSE COMPLETION: the batch was reported while its PvE card was still queued: state=%s cards=%d posted=%d complete=%v",
			got[0].State, got[0].Cards, got[0].Posted, got[0].Complete)
	}
	snap := tracker.Snapshot(p22Server)
	if len(snap) != 1 || snap[0].State != killfeed.BatchStillWaiting || snap[0].Cards != 1 || snap[0].Waiting != 1 {
		t.Fatalf("open batches %+v, want one batch waiting for its one card", snap)
	}

	p21Run(t, feed)
	pve.Flush()
	p21Await(t, "the batch to be reported", func() bool { return len(reports()) == 1 })
	r := reports()[0]
	if r.State != killfeed.BatchFullyDelivered || r.Cards != 1 || r.Posted != 1 || !r.Complete {
		t.Fatalf("report %+v, want the one card delivered", r)
	}
	if got := p22Texts(d, ch, "Walker"); got["Walker"] != 1 {
		t.Fatalf("Discord holds the PvE card %d times, want once", got["Walker"])
	}
}
