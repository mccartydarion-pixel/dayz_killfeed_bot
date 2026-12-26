package discord

import (
	"context"
	"time"
)

// The in-memory journal's side of migration 0152, with the semantics of
// repository.FeedCardRepository (which is covered against PostgreSQL by its integration tests).

func (j *memJournal) MarkUncertain(_ context.Context, key string, nonces []string, reason string, at time.Time) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.failAll || j.failUncertain {
		return errJournalDown
	}
	for _, r := range j.rows[key] {
		for _, n := range nonces {
			if r.card.Nonce == n && !r.dropped && !r.removed && r.card.MessageID == "" {
				if r.card.UncertainAt.IsZero() {
					r.card.UncertainAt = at
				}
				r.card.UncertainReason = reason
				j.uncertainWrites++
			}
		}
	}
	return nil
}

func (j *memJournal) ReleaseRefusedAttempt(_ context.Context, key, attemptNonce, owner string) (int64, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.failAll || j.failAttempts {
		return 0, errJournalDown
	}
	if attemptNonce == "" || owner == "" {
		return 0, nil
	}
	var n int64
	for _, r := range j.rows[key] {
		if r.card.AttemptNonce == attemptNonce && r.card.AttemptOwner == owner && r.card.MessageID == "" && !r.dropped && !r.removed {
			r.card.AttemptNonce, r.card.AttemptPos, r.card.AttemptSize = "", 0, 0
			r.card.AttemptChannelID, r.card.AttemptSender, r.card.AttemptOwner, r.card.AttemptAt = "", "", "", time.Time{}
			n++
		}
	}
	if n > 0 {
		j.refusedReleases++
	}
	return n, nil
}

// row is the journal row of nonce under key, as it stands (closed rows included).
func (j *memJournal) row(key, nonce string) (memJournalRow, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, r := range j.rows[key] {
		if r.card.Nonce == nonce {
			return *r, true
		}
	}
	return memJournalRow{}, false
}
