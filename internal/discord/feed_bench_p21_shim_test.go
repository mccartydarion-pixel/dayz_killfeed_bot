//go:build feedbench

package discord

// The part of the Phase 2.1 load harness that only this tree has: the journal's attempt record
// (migration 0150). On the baselines this file holds nothing; there the journal has no such calls.

import (
	"context"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

func (j *p21LoadJournal) RecordAttempt(ctx context.Context, feedKey string, a repository.FeedAttempt, takeover bool) (bool, error) {
	if err := j.stats.out(); err != nil {
		return false, err
	}
	defer j.stats.done("record_attempt", time.Now())
	return j.FeedCardRepository.RecordAttempt(ctx, feedKey, a, takeover)
}

func (j *p21LoadJournal) ReleaseAttempt(ctx context.Context, feedKey, attemptNonce string, except []string) error {
	if err := j.stats.out(); err != nil {
		return err
	}
	defer j.stats.done("release_attempt", time.Now())
	return j.FeedCardRepository.ReleaseAttempt(ctx, feedKey, attemptNonce, except)
}
