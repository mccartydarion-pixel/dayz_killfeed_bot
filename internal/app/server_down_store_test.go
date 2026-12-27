package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/nitrado"
	"github.com/yourname/dayz-killfeed/internal/ownerops"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

type memoryDownStore struct {
	open     map[int64]repository.ServerDownAlert
	failOpen int
}

func (m *memoryDownStore) Open(_ context.Context, id int64) (*repository.ServerDownAlert, error) {
	if m.failOpen > 0 {
		m.failOpen--
		return nil, errors.New("database unavailable")
	}
	if a, ok := m.open[id]; ok {
		return &a, nil
	}
	return nil, nil
}

func (m *memoryDownStore) Save(ctx context.Context, id int64, a repository.ServerDownAlert) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	a.DownSince = a.DownSince.Truncate(time.Microsecond) // what PostgreSQL keeps
	m.open[id] = a
	return nil
}

func (m *memoryDownStore) Close(_ context.Context, id int64) error {
	delete(m.open, id)
	return nil
}

// 2026-12-27: the bot restarted its reader (and once the whole process) during a gap, and the
// same outage was posted twice. A new watch now takes over the open alert.
func TestServerDownWatchDoesNotRepeatAnOpenAlertAfterARestart(t *testing.T) {
	ctx := context.Background()
	stopped := time.Date(2026, 12, 27, 21, 34, 43, 123456789, time.UTC)
	still := func(d time.Duration) ownerops.DownInput {
		now := stopped.Add(d)
		return ownerops.DownInput{Now: now, LastGrowth: stopped, LastListing: now}
	}
	store := &memoryDownStore{open: map[int64]repository.ServerDownAlert{}}
	tr := &fakeAlertTransport{}
	start := func() *serverDownWatch {
		return &serverDownWatch{guildID: 1, serverID: 39, notifier: newTestNotifier(tr), store: store}
	}

	first := start()
	if !first.ready(ctx) {
		t.Fatal("not ready")
	}
	stopping, cancel := context.WithCancel(ctx)
	cancel() // the worker is stopping while it posts: the alert is recorded all the same
	first.check(stopping, still(21*time.Minute))
	if strings.Join(tr.sends, ",") != "staff,dm" || len(store.open) != 1 {
		t.Fatalf("sends=%v stored=%v", tr.sends, store.open)
	}

	second := start()
	if !second.ready(ctx) {
		t.Fatal("not ready")
	}
	second.check(ctx, still(26*time.Minute))
	// The game answers while the logs are still: no news is not "back".
	answering := still(27 * time.Minute)
	answering.LastAnswer = answering.Now
	second.check(ctx, answering)
	if len(tr.sends) != 2 || len(tr.edits) != 0 {
		t.Fatalf("after the restart: sends=%v edits=%v", tr.sends, tr.edits)
	}

	now := stopped.Add(28 * time.Minute)
	second.check(ctx, ownerops.DownInput{Now: now, LastGrowth: now, LastListing: now})
	if len(tr.sends) != 2 || strings.Join(tr.edits, ",") != "staff/m1,dm/m2" || len(store.open) != 0 {
		t.Fatalf("back: sends=%v edits=%v stored=%v", tr.sends, tr.edits, store.open)
	}
}

func TestServerDownWatchRetriesTheStoredAlertThenGoesOn(t *testing.T) {
	ctx := context.Background()
	w := &serverDownWatch{notifier: newTestNotifier(&fakeAlertTransport{}), store: &memoryDownStore{failOpen: 1}}
	if w.ready(ctx) || !w.ready(ctx) {
		t.Fatal("one failed read must be retried, not ignored")
	}
	w = &serverDownWatch{notifier: newTestNotifier(&fakeAlertTransport{}), store: &memoryDownStore{failOpen: 100}}
	for i := 1; i < serverDownLoadTries; i++ {
		if w.ready(ctx) {
			t.Fatalf("gave up after %d tries", i)
		}
	}
	if !w.ready(ctx) || !w.ready(ctx) {
		t.Fatal("a database that never answers must not silence the alert for good")
	}
}

func TestAskGameCountsOnlyARealAnswer(t *testing.T) {
	now := time.Date(2026, 12, 27, 19, 0, 0, 0, time.UTC)
	zero := 0
	silent := ownerops.DownInput{Now: now, LastGrowth: now.Add(-12 * time.Minute)}
	ok := nitrado.GameserverLive{ServiceID: 7, Status: "started", PlayerCurrent: &zero}
	noCount, stopped, other := ok, ok, ok
	noCount.PlayerCurrent = nil // the real outages of December 2026: "started", no count
	stopped.Status = "stopped"
	other.ServiceID = 8
	for _, c := range []struct {
		name     string
		in       ownerops.DownInput
		live     nitrado.GameserverLive
		err      error
		answered bool
		gets     int
	}{
		{"an empty running server", silent, ok, nil, true, 1},
		{"started without a count", silent, noCount, nil, false, 1},
		{"stopped", silent, stopped, nil, false, 1},
		{"another service", silent, other, nil, false, 1},
		{"a failed read", silent, ok, errors.New("502"), false, 1},
		{"logs growing: not asked", ownerops.DownInput{Now: now, LastGrowth: now.Add(-9 * time.Minute)}, ok, nil, false, 0},
		{"no growth seen yet: not asked", ownerops.DownInput{Now: now}, ok, nil, false, 0},
	} {
		a := &App{}
		live := &fakeLive{live: c.live, err: c.err}
		a.registerCounterSource(39, counterSource{serviceID: "7", live: live})
		a.askGame(context.Background(), 39, c.in)
		if got := a.gameAnswers[39].Equal(now); got != c.answered || live.gets != c.gets {
			t.Errorf("%s: answered=%v reads=%d, want %v and %d", c.name, got, live.gets, c.answered, c.gets)
		}
	}
	// Without a registered worker there is nobody to ask, and nothing is assumed.
	a := &App{}
	a.askGame(context.Background(), 39, silent)
	if len(a.gameAnswers) != 0 {
		t.Error("an answer without a source")
	}
}
