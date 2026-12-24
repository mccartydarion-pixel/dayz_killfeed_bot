//go:build feedbench

package discord

// The fault runs of the feed harness (B09, core optimization phase 6): the same synthetic kill
// path as feed_bench_harness_test.go - persistence queue -> card queue -> Discord, all fakes -
// with Discord answering badly, a graceful stop, a restart, and then the event-by-event
// reconciliation of b09_rig_test.go. Waits (backoff, Retry-After, coalescing) are recorded and
// not slept, so the times printed are the harness's own cost and say nothing about production.
//
//	go test -tags feedbench -run TestFeedBenchFaults -count=1 -v ./internal/discord

import (
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

type benchFault struct {
	name      string
	script    func(n int, channel string, titles []string) b09Verdict
	deleteErr func() error
}

func TestFeedBenchFaults(t *testing.T) {
	faults := []benchFault{
		{name: "429 on every 10th request (Retry-After 1s)", script: func(n int, _ string, _ []string) b09Verdict {
			if n%10 == 0 {
				return b09Verdict{kind: b09RateLimited, retryAfter: "1"}
			}
			return b09Verdict{}
		}},
		{name: "timeouts: every 8th request unanswered, every 9th accepted with the reply lost", script: func(n int, _ string, _ []string) b09Verdict {
			switch {
			case n%9 == 0:
				return b09Verdict{kind: b09LostReply}
			case n%8 == 0:
				return b09Verdict{kind: b09Timeout}
			}
			return b09Verdict{}
		}},
		{name: "forbidden for requests 10 to 15", script: func(n int, _ string, _ []string) b09Verdict {
			if n >= 10 && n <= 15 {
				return b09Verdict{kind: b09Forbidden}
			}
			return b09Verdict{}
		}},
		{name: "deleted messages: every delete answers Unknown Message", deleteErr: func() error {
			return restErr(404, discordgo.ErrCodeUnknownMessage, "")
		}},
	}
	const kills, reps = 300, 3
	for _, fault := range faults {
		for _, mode := range []string{FeedModeImmediate, FeedModeRotating} {
			for rep := 1; rep <= reps; rep++ {
				slept := b09Setup(t)
				w := newB09World()
				w.script, w.deleteErr = fault.script, fault.deleteErr
				started := time.Now()
				p := w.start(t, mode, 50)
				p.acceptAll(1, kills)
				p.stop()
				atStop := w.reconcile(p.channel, p.key, b09Ledger())
				// The next process, with Discord still answering the same way.
				p2 := w.start(t, mode, 50)
				if mode == FeedModeImmediate {
					b09Await(t, "the next start to empty the journal", func() bool {
						return len(w.reconcile(p.channel, p.key, b09Ledger()).Waiting) == 0
					})
				}
				p2.stop()
				wall := time.Since(started)
				o := w.reconcile(p.channel, p.key, b09Ledger())
				var waited time.Duration
				for _, d := range *slept {
					waited += d
				}
				w.mu.Lock()
				requests, deletes := w.sends, w.deletes
				w.mu.Unlock()
				t.Logf("FAULT|%s|%s|rep %d|at stop: %s", fault.name, mode, rep, atStop)
				t.Logf("FAULT|%s|%s|rep %d|after restart: %s|send requests %d|delete requests %d|waits asked for %s|harness wall %s",
					fault.name, mode, rep, o, requests, deletes, waited, wall.Round(time.Millisecond))
				if !atStop.clean() || !o.clean() {
					t.Errorf("%s (%s, rep %d) does not reconcile: at stop %s; after restart %s", fault.name, mode, rep, atStop, o)
				}
				if o.Accepted != kills {
					t.Errorf("%s (%s, rep %d): %d kills stored, want %d", fault.name, mode, rep, o.Accepted, kills)
				}
				if mode == FeedModeImmediate && len(o.Posted)+len(o.FailedRow) != kills {
					t.Errorf("%s (immediate, rep %d): after the restart every card is posted or given up with a recorded reason: %s", fault.name, rep, o)
				}
			}
		}
	}
}
