package killfeed

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// owedStore is fakePersistenceStore with the identified inserts and the owed-card record, kept
// as the database keeps it: the owed row is written with the event and only then.
type owedStore struct {
	*fakePersistenceStore
	owed        []repository.OwedCard
	settleErr   error
	readErr     error
	rebuildErr  error
	rebuilds    int
	postProcess int
}

func newOwedStore() *owedStore { return &owedStore{fakePersistenceStore: newFakePersistenceStore()} }

func (s *owedStore) InsertKillIdentified(ctx context.Context, k repository.KillRecord) (int64, string, error) {
	if err := s.InsertKill(ctx, k); err != nil {
		return 0, "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(k.OwedCard) > 0 {
		s.owed = append(s.owed, repository.OwedCard{Key: repository.OwedCardKey{GuildID: k.GuildID, Kind: repository.OwedCardKill, Ref: k.Fingerprint}, ServerID: k.ServerID, Card: k.OwedCard, CreatedAt: time.Now()})
	}
	return int64(len(s.kills)), k.Fingerprint, nil
}

func (s *owedStore) InsertDeathIdentified(ctx context.Context, d repository.DeathRecord) (string, error) {
	if err := s.InsertDeath(ctx, d); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(d.OwedCard) > 0 {
		s.owed = append(s.owed, repository.OwedCard{Key: repository.OwedCardKey{GuildID: d.GuildID, Kind: repository.OwedCardDeath, Ref: d.Fingerprint}, ServerID: d.ServerID, Card: d.OwedCard, CreatedAt: time.Now()})
	}
	return d.Fingerprint, nil
}

func (s *owedStore) OwedCards(_ context.Context, guildID, serverID int64, _ time.Duration, limit int) ([]repository.OwedCard, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readErr != nil {
		return nil, s.readErr
	}
	var out []repository.OwedCard
	for _, o := range s.owed {
		if o.Key.GuildID == guildID && o.ServerID == serverID && len(out) < limit {
			if o.Age == 0 {
				o.Age = time.Since(o.CreatedAt)
			}
			out = append(out, o)
		}
	}
	return out, nil
}

func (s *owedStore) SettleOwedCard(_ context.Context, key repository.OwedCardKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settleErr != nil {
		return s.settleErr
	}
	for i, o := range s.owed {
		if o.Key == key {
			s.owed = append(s.owed[:i], s.owed[i+1:]...)
			break
		}
	}
	return nil
}

func (s *owedStore) owedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.owed)
}

// The post-kill and post-death work, counted: a recovery must never run it.
func (s *owedStore) ProcessPersistedKill(context.Context, int64, repository.KillRecord, *Event) {
	s.mu.Lock()
	s.postProcess++
	s.mu.Unlock()
}

func (s *owedStore) ProcessPersistedDeath(context.Context, repository.DeathRecord, *Event) {
	s.mu.Lock()
	s.postProcess++
	s.mu.Unlock()
}

func (s *owedStore) RebuildKillCard(_ context.Context, _ repository.OwedCardKey, ev *Event) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rebuildErr != nil {
		return false, s.rebuildErr
	}
	s.rebuilds++
	return true, nil
}

func (s *owedStore) RebuildDeathCard(ctx context.Context, key repository.OwedCardKey, ev *Event) (bool, error) {
	return s.RebuildKillCard(ctx, key, ev)
}

func owedKill(weapon string) *Event {
	dist := 312.5
	return &Event{Type: EventPlayerKill, Timestamp: time.Date(2026, 9, 21, 12, 0, 0, 0, time.UTC), TimeOfDay: "12:00:00", Weapon: weapon, Ammo: "Bullet_308Win", Distance: &dist, HitZone: "Head",
		Killer: &PlayerRef{ID: "killer-id", Name: "Killer", Position: &Position{X: 1, Y: 2, Z: 3}}, Victim: &PlayerRef{ID: "victim-id", Name: "Victim", Position: &Position{X: 4, Y: 5, Z: 6}},
		Raw: "12:00:00 | raw line that must not be stored"}
}

func owedDeath() *Event {
	return &Event{Type: EventPlayerDeath, Timestamp: time.Date(2026, 9, 21, 12, 5, 0, 0, time.UTC), Player: &PlayerRef{ID: "victim-id", Name: "Victim"}, Cause: DeathCauseEnvironment, Dead: true}
}

// owedQueue is a queue on store with the record on, not running: the test is its goroutine.
func owedQueue(store *owedStore, cfg CardRecoveryConfig) *PersistenceQueue {
	q := NewPersistenceQueueWithServerID(store, 7, 70, "svc")
	q.SetKillPostProcessor(store)
	q.SetDeathPostProcessor(store)
	if cfg.Window == 0 {
		cfg.Window = time.Hour
	}
	q.SetCardRecovery(cfg)
	return q
}

// The snapshot holds what the card shows from the log line and nothing else: no coordinates, no
// raw line. It comes back as the same event fields.
func TestCardSnapshotRoundTrip(t *testing.T) {
	ev := owedKill("M4-A1")
	ev.FinalHit = &FinalHit{}
	raw, err := CardSnapshot(ev)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"raw line", "Position", "position", "\"X\"", "\"x\""} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("the snapshot holds %q: %s", forbidden, raw)
		}
	}
	back, err := EventFromCardSnapshot(raw)
	if err != nil {
		t.Fatal(err)
	}
	if back.Type != ev.Type || !back.Timestamp.Equal(ev.Timestamp) || back.TimeOfDay != ev.TimeOfDay || back.Weapon != ev.Weapon || back.Ammo != ev.Ammo ||
		back.Distance == nil || *back.Distance != *ev.Distance || back.HitZone != ev.HitZone || back.FinalHit == nil ||
		back.Killer == nil || back.Killer.Name != "Killer" || back.Killer.ID != "killer-id" || back.Killer.Position != nil ||
		back.Victim == nil || back.Victim.Name != "Victim" || back.Victim.ID != "victim-id" || back.Raw != "" {
		t.Fatalf("the snapshot came back as %+v", back)
	}
	if _, err := CardSnapshot(&Event{Type: EventPlayerConnect}); err == nil {
		t.Fatal("an event with no card got a snapshot")
	}
	if _, err := EventFromCardSnapshot([]byte(`{"v":99,"type":"PLAYER_KILL"}`)); err == nil {
		t.Fatal("an unknown snapshot version was read")
	}
}

// With the record off (the default of a queue nobody switched on) an event is stored exactly as
// before: no snapshot goes to the insert and the event names no owed row.
func TestCardRecoveryOffStoresEventsAsBefore(t *testing.T) {
	store := newOwedStore()
	q := NewPersistenceQueueWithServerID(store, 7, 70, "svc")
	var seen *Event
	q.SetKillPersistedHook(func(ev *Event) { seen = ev })
	if err := q.persistOne(context.Background(), owedKill("M4-A1")); err != nil {
		t.Fatal(err)
	}
	if len(store.kills) != 1 || len(store.kills[0].OwedCard) != 0 || store.owedCount() != 0 || seen == nil || seen.CardOwed != nil {
		t.Fatalf("kills %d, snapshot %d bytes, owed rows %d, event %+v", len(store.kills), len(store.kills[0].OwedCard), store.owedCount(), seen)
	}
	q.RecoverOwedCards(context.Background()) // and nothing is looked for
	if s := q.CardRecovery(); s.Enabled || s.Looks != 0 {
		t.Fatalf("%+v", s)
	}
}

// On: the kill and the death are each stored with their owed row, and the hook sees which row
// its card is owed to. A hook that ends without anyone keeping the card - no publisher, no
// destination, maintenance, another feed took the event - leaves no owed row behind.
func TestCardRecoveryClosesRowsNobodyKeeps(t *testing.T) {
	store := newOwedStore()
	q := owedQueue(store, CardRecoveryConfig{})
	var owedAtHook []int
	var keys []repository.OwedCardKey
	hook := func(ev *Event) {
		owedAtHook = append(owedAtHook, store.owedCount())
		if ev.CardOwed != nil {
			keys = append(keys, *ev.CardOwed)
		}
	}
	q.SetKillPersistedHook(hook)
	q.SetDeathPersistedHook(hook)
	if err := q.persistOne(context.Background(), owedKill("M4-A1")); err != nil {
		t.Fatal(err)
	}
	if err := q.persistOne(context.Background(), owedDeath()); err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || keys[0].Kind != repository.OwedCardKill || keys[1].Kind != repository.OwedCardDeath || keys[0].GuildID != 7 || keys[0].Ref != store.kills[0].Fingerprint {
		t.Fatalf("keys = %+v", keys)
	}
	if owedAtHook[0] != 1 || owedAtHook[1] != 1 || store.owedCount() != 0 {
		t.Fatalf("owed rows at each hook %v (want one each), afterwards %d (want none)", owedAtHook, store.owedCount())
	}
	// The same line again is a duplicate: nothing is owed, nothing is published.
	hooks := len(owedAtHook)
	if err := q.persistOne(context.Background(), owedKill("M4-A1")); err != nil {
		t.Fatal(err)
	}
	if len(owedAtHook) != hooks || store.owedCount() != 0 {
		t.Fatalf("a duplicate line ran the hook or left an owed row (%d rows)", store.owedCount())
	}
}

// What the feed answers decides the row: a card the feed recorded or holds keeps the queue's
// hands off the row (the feed's claim removes it); anything else closes it.
func TestCardRecoveryLeavesTheRowToTheFeedThatTookTheCard(t *testing.T) {
	for handoff, wantRows := range map[CardHandoff]int{CardRecorded: 1, CardHeld: 1, CardElsewhere: 1, CardLater: 1, CardNotTaken: 0} {
		store := newOwedStore()
		q := owedQueue(store, CardRecoveryConfig{})
		q.SetKillPersistedHook(func(ev *Event) { ev.CardHandoff = handoff })
		if err := q.persistOne(context.Background(), owedKill("M4-A1")); err != nil {
			t.Fatal(err)
		}
		// (The fake has no feed: a row the feed would have removed by its claim is still there.)
		if store.owedCount() != wantRows {
			t.Fatalf("handoff %d: %d owed rows, want %d", handoff, store.owedCount(), wantRows)
		}
	}
}

// The look: every due row is rebuilt from its snapshot by reads, handed to the same hook marked
// as recovered, and counted by what the feed answered. Nothing of the event runs again.
func TestCardRecoveryRebuildsAndHandsOverWithoutRunningTheEvent(t *testing.T) {
	store := newOwedStore()
	q := owedQueue(store, CardRecoveryConfig{})
	answer := CardHeld // the first process: its feed holds the cards, and it dies
	var recovered []*Event
	hook := func(ev *Event) {
		if ev.CardRecovered {
			recovered = append(recovered, ev)
		}
		ev.CardHandoff = answer
	}
	q.SetKillPersistedHook(hook)
	q.SetDeathPersistedHook(hook)
	if err := q.persistOne(context.Background(), owedKill("M4-A1")); err != nil {
		t.Fatal(err)
	}
	if err := q.persistOne(context.Background(), owedDeath()); err != nil {
		t.Fatal(err)
	}
	kills, deaths, post := len(store.kills), len(store.deaths), store.postProcess
	if store.owedCount() != 2 || post != 2 {
		t.Fatalf("the fixture is wrong: %d owed rows, post-processing ran %d times", store.owedCount(), post)
	}

	next := owedQueue(store, CardRecoveryConfig{})
	next.SetKillPersistedHook(hook)
	next.SetDeathPersistedHook(hook)
	answer = CardRecorded
	next.RecoverOwedCards(context.Background())
	if len(recovered) != 2 {
		t.Fatalf("%d cards handed over, want 2", len(recovered))
	}
	k, d := recovered[0], recovered[1]
	if k.Type != EventPlayerKill || k.Weapon != "M4-A1" || k.Killer.Name != "Killer" || k.Victim.Name != "Victim" || k.GuildID != 7 || k.ServerID != 70 ||
		k.CardOwed == nil || k.CardOwed.Kind != repository.OwedCardKill || k.CardOwedAt.IsZero() || d.Type != EventPlayerDeath || d.Player.Name != "Victim" || d.CardOwed.Kind != repository.OwedCardDeath {
		t.Fatalf("recovered events: %+v / %+v", k, d)
	}
	if len(store.kills) != kills || len(store.deaths) != deaths || store.postProcess != post || store.rebuilds != 2 {
		t.Fatalf("the look wrote or ran something: kills %d->%d, deaths %d->%d, post-processing %d->%d, rebuilds %d", kills, len(store.kills), deaths, len(store.deaths), post, store.postProcess, store.rebuilds)
	}
	if s := next.CardRecovery(); s.Recovered != 2 || s.Looks != 1 || !s.Enabled {
		t.Fatalf("%+v", s)
	}
}

// Every other end of a row: too old (closed, reported, never handed over), unreadable (closed),
// its event unreadable just now (kept), nobody keeps the card (closed), the feed cannot record
// it now (kept), recorded elsewhere (the claim removed it).
func TestCardRecoveryRowOutcomes(t *testing.T) {
	seed := func(store *owedStore) {
		q := owedQueue(store, CardRecoveryConfig{})
		q.SetKillPersistedHook(func(ev *Event) { ev.CardHandoff = CardHeld })
		if err := q.persistOne(context.Background(), owedKill("M4-A1")); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("older than the window", func(t *testing.T) {
		store := newOwedStore()
		seed(store)
		store.owed[0].Age = time.Hour + time.Second
		var expired []string
		handed := 0
		q := owedQueue(store, CardRecoveryConfig{Window: time.Hour, OnExpired: func(kind string) { expired = append(expired, kind) }})
		q.SetKillPersistedHook(func(*Event) { handed++ })
		q.RecoverOwedCards(context.Background())
		if handed != 0 || store.rebuilds != 0 || store.owedCount() != 0 || len(expired) != 1 || expired[0] != repository.OwedCardKill || q.CardRecovery().Expired != 1 {
			t.Fatalf("handed %d, rebuilds %d, owed %d, expired %v, %+v", handed, store.rebuilds, store.owedCount(), expired, q.CardRecovery())
		}
	})
	t.Run("just inside the window", func(t *testing.T) {
		store := newOwedStore()
		seed(store)
		store.owed[0].Age = time.Hour - time.Second
		handed := 0
		q := owedQueue(store, CardRecoveryConfig{Window: time.Hour})
		q.SetKillPersistedHook(func(ev *Event) { handed++; ev.CardHandoff = CardRecorded })
		q.RecoverOwedCards(context.Background())
		if handed != 1 || q.CardRecovery().Recovered != 1 {
			t.Fatalf("handed %d, %+v", handed, q.CardRecovery())
		}
	})
	t.Run("unreadable snapshot", func(t *testing.T) {
		store := newOwedStore()
		seed(store)
		store.owed[0].Card = []byte(`{"v":1,"type":"PLAYER_CONNECT"}`) // not a kill
		handed := 0
		q := owedQueue(store, CardRecoveryConfig{})
		q.SetKillPersistedHook(func(*Event) { handed++ })
		q.RecoverOwedCards(context.Background())
		if handed != 0 || store.owedCount() != 0 || q.CardRecovery().Unreadable != 1 {
			t.Fatalf("handed %d, owed %d, %+v", handed, store.owedCount(), q.CardRecovery())
		}
	})
	t.Run("the event cannot be read just now", func(t *testing.T) {
		store := newOwedStore()
		seed(store)
		store.rebuildErr = errors.New("db timeout")
		handed := 0
		q := owedQueue(store, CardRecoveryConfig{})
		q.SetKillPersistedHook(func(*Event) { handed++ })
		q.RecoverOwedCards(context.Background())
		if handed != 0 || store.owedCount() != 1 || q.CardRecovery().Later != 1 {
			t.Fatalf("handed %d, owed %d, %+v", handed, store.owedCount(), q.CardRecovery())
		}
	})
	t.Run("nobody keeps the card", func(t *testing.T) {
		store := newOwedStore()
		seed(store)
		q := owedQueue(store, CardRecoveryConfig{})
		q.SetKillPersistedHook(func(*Event) {}) // maintenance, no destination, no publisher
		q.RecoverOwedCards(context.Background())
		if store.owedCount() != 0 || q.CardRecovery().NotMade != 1 {
			t.Fatalf("owed %d, %+v", store.owedCount(), q.CardRecovery())
		}
	})
	t.Run("the feed cannot record it now", func(t *testing.T) {
		store := newOwedStore()
		seed(store)
		q := owedQueue(store, CardRecoveryConfig{})
		q.SetKillPersistedHook(func(ev *Event) { ev.CardHandoff = CardLater })
		q.RecoverOwedCards(context.Background())
		if store.owedCount() != 1 || q.CardRecovery().Later != 1 {
			t.Fatalf("owed %d, %+v", store.owedCount(), q.CardRecovery())
		}
	})
	t.Run("the record cannot be read", func(t *testing.T) {
		store := newOwedStore()
		seed(store)
		store.readErr = errors.New("db down")
		q := owedQueue(store, CardRecoveryConfig{})
		q.RecoverOwedCards(context.Background())
		if store.owedCount() != 1 || q.CardRecovery().Failures != 1 {
			t.Fatalf("owed %d, %+v", store.owedCount(), q.CardRecovery())
		}
	})
}

// One look is bounded: at most Batch rows, whatever is owed.
func TestCardRecoveryLookIsBounded(t *testing.T) {
	store := newOwedStore()
	q := owedQueue(store, CardRecoveryConfig{})
	q.SetKillPersistedHook(func(ev *Event) { ev.CardHandoff = CardHeld })
	for i := 0; i < 120; i++ {
		ev := owedKill("M4-A1")
		ev.Timestamp = ev.Timestamp.Add(time.Duration(i) * time.Second)
		ev.TimeOfDay = ev.Timestamp.Format("15:04:05")
		if err := q.persistOne(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
	}
	if store.owedCount() != 120 {
		t.Fatalf("the fixture is wrong: %d owed rows", store.owedCount())
	}
	next := owedQueue(store, CardRecoveryConfig{})
	handed := 0
	next.SetKillPersistedHook(func(ev *Event) { handed++; ev.CardHandoff = CardRecorded })
	next.RecoverOwedCards(context.Background())
	if handed != defaultCardRecoveryBatch {
		t.Fatalf("one look handed over %d cards, want %d", handed, defaultCardRecoveryBatch)
	}
}

// Another server's rows are not this queue's.
func TestCardRecoveryTakesOnlyItsOwnServersRows(t *testing.T) {
	store := newOwedStore()
	q := owedQueue(store, CardRecoveryConfig{})
	q.SetKillPersistedHook(func(ev *Event) { ev.CardHandoff = CardHeld })
	if err := q.persistOne(context.Background(), owedKill("M4-A1")); err != nil {
		t.Fatal(err)
	}
	other := NewPersistenceQueueWithServerID(store, 7, 71, "svc")
	other.SetCardRecovery(CardRecoveryConfig{Window: time.Hour})
	handed := 0
	other.SetKillPersistedHook(func(*Event) { handed++ })
	other.RecoverOwedCards(context.Background())
	if handed != 0 || store.owedCount() != 1 {
		t.Fatalf("server 71 took server 70's row: handed %d, owed %d", handed, store.owedCount())
	}
}
