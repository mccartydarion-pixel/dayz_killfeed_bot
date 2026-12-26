package discord

import "github.com/yourname/dayz-killfeed/internal/killfeed"

// Where a confirmed card is counted (Phase 2.2, section 4).
//
// A feed confirms a card once (confirmCards). That one confirmation is given exactly one
// membership, so that for a server and route, since the counters started in this process:
//
//	distinct cards confirmed (Delivered)
//	    = confirmed inside their batch            (ConfirmedInBatch)
//	    + confirmed after their batch's report    (ConfirmedAfterReport)
//	    + carried in from before this process     (ConfirmedReplayed + ConfirmedRecovered)
//	    + confirmed with no batch known           (ConfirmedUnattributed)
//
// The batch side of the same boundary is killfeed.Batches.Totals: its CardsConfirmed plus the
// confirmed cards of the batches still open equals ConfirmedInBatch summed over the server's
// routes. Messages, requests, attempted positions, retries and repeated confirmations are other
// units, counted elsewhere (RouteDelivery), and are in none of these.
//
// The producer (QueuedPve, ConfirmedPve) and the recovery path (replayed, recovered) are
// dimensions of their own: a card has one membership, and independently one producer.

// membership is the one class a confirmed card is counted in.
type membership uint8

const (
	memberUnattributed membership = iota
	memberInBatch
	memberAfterReport
	memberReplayed
	memberRecovered
)

// cardMembership decides the class from the tracker's answer and what the feed knows of the
// card. The tracker's word comes first: a card it counted inside a batch is that batch's. A
// card restored or rebuilt after a restart carries no read clock, so the tracker never knows it.
func cardMembership(attr killfeed.CardAttribution, it feedItem) membership {
	switch attr {
	case killfeed.CardInBatch:
		return memberInBatch
	case killfeed.CardAfterReport:
		return memberAfterReport
	}
	switch {
	case it.rebuilt:
		return memberRecovered
	case it.replayed:
		return memberReplayed
	}
	return memberUnattributed
}

// recordAttribution counts one confirmed card in its class and, for a PvE card, in its producer.
func (l *DeliveryLedger) recordAttribution(scope DeliveryScope, route string, m membership, origin string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	switch m {
	case memberInBatch:
		r.ConfirmedInBatch++
	case memberAfterReport:
		r.ConfirmedAfterReport++
	case memberReplayed:
		r.ConfirmedReplayed++
	case memberRecovered:
		r.ConfirmedRecovered++
	default:
		r.ConfirmedUnattributed++
	}
	if origin == OriginPve {
		r.ConfirmedPve++
	}
}

// recordQueuedPve counts PVE_FEED cards handed to the shared death feed (a part of Queued).
func (l *DeliveryLedger) recordQueuedPve(scope DeliveryScope, route string, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.QueuedPve += int64(n)
}

// ConfirmedOutOfBatch is the confirmed cards that belong to no batch of this process: carried in
// (replayed, recovered) and unattributed.
func (r RouteDelivery) ConfirmedOutOfBatch() int64 {
	return r.ConfirmedReplayed + r.ConfirmedRecovered + r.ConfirmedUnattributed
}

// ConfirmedUnclassified is confirmed cards no feed classified: Delivered counts direct sends of
// a route too (a publisher without a feed). Zero for a route whose cards all go through a feed.
func (r RouteDelivery) ConfirmedUnclassified() int64 {
	return r.Delivered - r.ConfirmedInBatch - r.ConfirmedAfterReport - r.ConfirmedOutOfBatch()
}
