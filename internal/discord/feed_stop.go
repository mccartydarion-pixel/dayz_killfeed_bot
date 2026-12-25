package discord

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Bounded stop (production hardening PH03). A feed that is told to stop makes one last pass, and
// that pass has a deadline:
//
//   - no request to Discord starts at or after the deadline, and the context every request of the
//     feed carries is cancelled at it, so nothing is sent late by a feed nobody owns any more;
//   - a Retry-After or a backoff is waited only when all of it fits before the deadline. It is
//     never shortened. A card whose wait does not fit is not sent: it stays recorded for the next
//     start (or, for a feed with no durable record, is counted as dropped - never posted late);
//   - while stopping, a 429 comes back to the feed instead of being slept on inside discordgo,
//     so the deadline applies to that wait too.
//
// The deadline is the process's shutdown deadline when one is set (SetShutdownDeadline), so a
// shutdown has one clock; otherwise (a single worker restarting) it is FeedStopBudget after the
// stop began.

// FeedStopBudget is how long a stopping feed's last pass may take when the process itself is not
// shutting down. It fits, with the wait for the persistence drain before it
// (internal/app.feedFinalFlushWait), inside the time a worker is given to stop.
var FeedStopBudget = 5 * time.Second

var shutdownDeadlineNanos atomic.Int64

// SetShutdownDeadline tells every feed the moment by which its last pass must have ended because
// the process is shutting down. The zero time clears it.
func SetShutdownDeadline(t time.Time) {
	if t.IsZero() {
		shutdownDeadlineNanos.Store(0)
		return
	}
	shutdownDeadlineNanos.Store(t.UnixNano())
}

func shutdownDeadline() time.Time {
	if n := shutdownDeadlineNanos.Load(); n != 0 {
		return time.Unix(0, n)
	}
	return time.Time{}
}

// nonceOptionSender is nonceSender with request options (the stop context). Optional: a sender
// without it is called through nonceSender.
type nonceOptionSender interface {
	ChannelMessageSendNonceOptions(channelID string, data *discordgo.MessageSend, nonce string, options ...discordgo.RequestOption) (*discordgo.Message, error)
}

// beginStop fixes the deadline of the last pass, once. It runs when Run's context ends - on its
// own goroutine as well as in Run's loop, because Run may at that moment be inside a request or
// a wait that only the stop can end.
func (f *RotatingFeed) beginStop() {
	f.stopOnce.Do(f.beginStopOnce)
}

func (f *RotatingFeed) beginStopOnce() {
	now := deliveryNow()
	deadline := now.Add(FeedStopBudget)
	if p := shutdownDeadline(); !p.IsZero() {
		deadline = p
	}
	f.mu.Lock()
	f.stopDeadline = deadline
	cancel := f.cancelSend
	if cancel != nil {
		if left := deadline.Sub(now); left > 0 {
			f.stopTimer = time.AfterFunc(left, cancel)
		} else {
			cancel()
		}
	}
	if f.journalParent == nil {
		f.journalParent, f.cancelJournal = context.WithCancel(context.Background())
	}
	// Real time, like the send timer above: both end calls that are waiting on another system.
	f.journalTimer = time.AfterFunc(max(deadline.Sub(now), 0)+feedStopJournalGrace, f.cancelJournal)
	stopCh := f.stopCh
	f.mu.Unlock()
	if stopCh != nil {
		close(stopCh)
	}
}

// stopDeadlineNow is the deadline of the last pass; zero while the feed is not stopping.
func (f *RotatingFeed) stopDeadlineNow() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopDeadline
}

// pastStopDeadline reports whether the feed is stopping and its last pass is out of time.
func (f *RotatingFeed) pastStopDeadline() bool {
	deadline := f.stopDeadlineNow()
	return !deadline.IsZero() && !deliveryNow().Before(deadline)
}

func (f *RotatingFeed) bound() deliveryBound {
	return deliveryBound{deadline: f.stopDeadlineNow, interrupt: f.stopCh, notBefore: f.holdUntil}
}

// holdUntil notes that Discord asked for no request before t (a Retry-After this feed has not
// waited out).
func (f *RotatingFeed) holdUntil(t time.Time) {
	f.mu.Lock()
	if t.After(f.rateLimitedUntil) {
		f.rateLimitedUntil = t
	}
	f.mu.Unlock()
}

// awaitRateLimit waits out a Retry-After the feed still owes Discord before its next request.
// It reports false when the wait cannot be made now - it does not fit before the stop deadline,
// or the feed is running and the wait is above the cap a send may block for - and then the
// caller keeps its cards and sends nothing. The wait is never shortened.
func (f *RotatingFeed) awaitRateLimit() (ok bool, wait time.Duration) {
	for {
		f.mu.Lock()
		until := f.rateLimitedUntil
		f.mu.Unlock()
		wait = until.Sub(deliveryNow())
		if until.IsZero() || wait <= 0 {
			return true, 0
		}
		if deadline := f.stopDeadlineNow(); !deadline.IsZero() {
			if until.After(deadline) {
				return false, wait
			}
		} else if wait > deliveryMaxRetryAfter {
			return false, wait
		}
		if deliveryPause(wait, f.stopCh) {
			continue // the stop began meanwhile: decide again, against its deadline
		}
		f.mu.Lock()
		if f.rateLimitedUntil.Equal(until) {
			f.rateLimitedUntil = time.Time{}
		}
		f.mu.Unlock()
		return true, 0
	}
}

// feedStopJournalGrace is the least a journal operation is given once the feed is stopping, also
// past the stop deadline: recording what was not sent, so that the next start can send it, is
// the one thing a stopping feed still has to do then. The shutdown keeps a margin for it
// (internal/app.shutdownFeedMargin).
var feedStopJournalGrace = time.Second

// journalContext is the context of one journal operation: feedJournalTimeout while the feed
// runs. Once it is stopping, no more than what is left before its deadline (and never less than
// feedStopJournalGrace), so that a database that does not answer cannot hold a stop for
// feedJournalTimeout per operation. An operation already under way when the stop begins ends
// with the deadline plus that grace (beginStopOnce cancels journalParent then).
func (f *RotatingFeed) journalContext() (context.Context, context.CancelFunc) {
	timeout := feedJournalTimeout
	f.mu.Lock()
	if f.journalParent == nil {
		f.journalParent, f.cancelJournal = context.WithCancel(context.Background())
	}
	parent, deadline := f.journalParent, f.stopDeadline
	f.mu.Unlock()
	if !deadline.IsZero() {
		left := deadline.Sub(deliveryNow())
		if left < feedStopJournalGrace {
			left = feedStopJournalGrace
		}
		if left < timeout {
			timeout = left
		}
		if parent.Err() != nil {
			parent = context.Background() // past the deadline: the grace alone bounds it
		}
	}
	return context.WithTimeout(parent, timeout)
}

// requestOptions are the options every Discord request of this feed carries: the feed's send
// context (cancelled at the stop deadline) and, once stopping, no rate-limit sleep inside
// discordgo.
func (f *RotatingFeed) requestOptions() []discordgo.RequestOption {
	f.mu.Lock()
	ctx := f.sendCtx
	stopping := !f.stopDeadline.IsZero()
	f.mu.Unlock()
	var options []discordgo.RequestOption
	if ctx != nil {
		options = append(options, discordgo.WithContext(ctx))
	}
	if stopping {
		options = append(options, discordgo.WithRetryOnRatelimit(false))
	}
	return options
}

// openSendContext gives the feed the context its requests carry; the returned func ends it.
func (f *RotatingFeed) openSendContext() (end func()) {
	ctx, cancel := context.WithCancel(context.Background())
	f.mu.Lock()
	f.sendCtx, f.cancelSend = ctx, cancel
	f.mu.Unlock()
	return func() {
		f.mu.Lock()
		if f.stopTimer != nil {
			f.stopTimer.Stop()
		}
		if f.journalTimer != nil {
			f.journalTimer.Stop() // Run has returned: nothing of this feed is under way
		}
		f.mu.Unlock()
		cancel()
	}
}

// Running reports whether Run has not returned yet (it never blocks, unlike WaitDone).
func (f *RotatingFeed) Running() bool {
	if f == nil {
		return false
	}
	select {
	case <-f.done:
		return false
	default:
		return true
	}
}
