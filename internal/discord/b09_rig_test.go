package discord

// B09 (core optimization, phase 6): the rig of the shutdown tests. Everything here is a fake:
// a store that keeps what was committed, a Discord that keeps what it accepted, and the feed
// journal. The production pieces under test are killfeed.PersistenceQueue and RotatingFeed,
// wired and stopped in the order runServerWorker uses (internal/app/server_worker.go): the
// engine has returned, the queue drains, then the feeds make their final flush.
//
// Every event has a synthetic id ("ev-0001"). It is the kill's weapon, so it is part of the
// durable key, and it is the card's title, so the reconciliation can follow one event from the
// store to the journal to the channel.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// What the fake Discord does with one send request.
type b09Kind int

const (
	b09Accept      b09Kind = iota // the message is created and the reply arrives
	b09LostReply                  // the message is created, the reply never arrives (a timeout to the bot)
	b09Timeout                    // nothing is created, no reply
	b09RateLimited                // 429 with Retry-After
	b09Forbidden                  // 403 / 50013 missing permission
	b09Gone                       // 404 / 10003 unknown channel
	b09Rejected                   // 400: the payload is refused for good
)

type b09Verdict struct {
	kind       b09Kind
	retryAfter string
}

var (
	errB09NoReply = errors.New("b09: no reply from Discord (i/o timeout)")
	errB09Dead    = errors.New("b09: this process was killed")
)

// b09Post is one message that exists in a channel.
type b09Post struct {
	id, channel, nonce string
	titles             []string
	// confirmed: some process received Discord's reply for it. A post that exists and was never
	// confirmed is the ambiguous case.
	confirmed bool
	deleted   bool
	// at is when Discord created the message.
	at time.Time
	// byHuman: not written by a bot (a fixture message that only looks like a card).
	byHuman bool
	// byOtherBot: written by another bot; viaForeignHook: by a webhook that is not ours.
	byOtherBot     bool
	viaForeignHook bool
}

// b09World is what outlives a process: the store, Discord's channels and the feed journal.
type b09World struct {
	mu         sync.Mutex
	posts      []*b09Post
	byNonce    map[string]*b09Post
	sends      int
	sendNonces []string
	// script decides send number n (from 1). nil accepts everything.
	script func(n int, channel string, titles []string) b09Verdict
	// hold makes send number n wait until its channel is closed; held announces it.
	hold map[int]chan struct{}
	held chan int
	// deleteErr, when set, answers every delete.
	deleteErr func() error
	deletes   int

	journal *memJournal
	// recordGate makes the journal's Record wait; recordHeld announces it.
	recordGate chan struct{}
	recordHeld chan struct{}

	store *b09Store
	// rotatingJournalOff starts rotating feeds with the journal switched off (the pre-PH04 feed).
	rotatingJournalOff bool
	// historyErr, when set, answers every read of a channel's messages (PH05): a bot without
	// Read Message History, or a timeout. reads counts the reads.
	historyErr error
	reads      int
	// cardRecoveryOff starts workers without the owed-card record (FEED_CARD_RECOVERY=off, and
	// every release before it): events are stored with no owed row and none is looked for.
	cardRecoveryOff bool
	// recoveryMinAge is how long an owed row must have waited before a worker rebuilds its card
	// (CardRecoveryConfig.MinAge); zero = no wait.
	recoveryMinAge time.Duration
	// claimGate makes the journal's RecordClaim wait; claimHeld announces it.
	claimGate chan struct{}
	claimHeld chan struct{}
	// openGate makes the journal's Open wait after it has read, so that what it returns is
	// older than what is in the journal by the time it is used; openHeld announces it.
	openGate chan struct{}
	openHeld chan struct{}
	// holdIf makes every send it says yes to wait on sendGate; sendHeld announces each one.
	holdIf   func(titles []string) bool
	sendGate chan struct{}
	sendHeld chan struct{}
	// readGate makes a read of a channel's messages wait before it looks at the channel;
	// readHeld announces it. The gate is taken without the world's lock held.
	readGate chan struct{}
	readHeld chan struct{}
	// cardsPerMessage, when set, is every feed's group limit, set before the feed runs.
	cardsPerMessage int
	// ownIDUnknown: the bot does not know its own user id (the gateway is not ready).
	ownIDUnknown bool
	// replyText, when set, is what Discord answers with for a card's text, in the reply to a
	// send and in a channel's messages: Discord stores some text differently from how it was sent.
	replyText func(string) string
}

// shownAs is the text Discord answers with for a card sent as title. Caller holds w.mu.
func (w *b09World) shownAs(title string) string {
	if w.replyText != nil {
		return w.replyText(title)
	}
	return title
}

// forgetNonces is Discord a few minutes later: it no longer remembers any nonce, so a create
// that repeats one makes a new message.
func (w *b09World) forgetNonces() {
	w.mu.Lock()
	w.byNonce = map[string]*b09Post{}
	w.mu.Unlock()
}

// ChannelMessages is the channel's messages still there, newest first, as Discord returns them.
func (h *b09Handle) ChannelMessages(channelID string, limit int, before, _, _ string, _ ...discordgo.RequestOption) ([]*discordgo.Message, error) {
	if h.dead.Load() {
		return nil, errB09Dead
	}
	w := h.w
	w.mu.Lock()
	gate, heldCh := w.readGate, w.readHeld
	w.mu.Unlock()
	if gate != nil {
		heldCh <- struct{}{}
		<-gate
	}
	if h.dead.Load() {
		return nil, errB09Dead
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reads++
	if w.historyErr != nil {
		return nil, w.historyErr
	}
	var out []*discordgo.Message
	start := len(w.posts) - 1
	if before != "" {
		for i, p := range w.posts {
			if p.id == before {
				start = i - 1
				break
			}
		}
	}
	for i := start; i >= 0 && len(out) < limit; i-- {
		p := w.posts[i]
		if p.channel != channelID || p.deleted {
			continue
		}
		embeds := make([]*discordgo.MessageEmbed, len(p.titles))
		for k, title := range p.titles {
			embeds[k] = &discordgo.MessageEmbed{Title: w.shownAs(title)}
		}
		msg := &discordgo.Message{ID: p.id, ChannelID: p.channel, Embeds: embeds, Timestamp: p.at, Author: &discordgo.User{ID: b09BotID, Bot: true}}
		switch {
		case p.byHuman:
			msg.Author = &discordgo.User{ID: "someone"}
		case p.byOtherBot:
			msg.Author = &discordgo.User{ID: "another-bot", Bot: true, Username: "Champion"}
		case p.viaForeignHook:
			msg.Author = &discordgo.User{ID: "hook-foreign", Bot: true, Username: "Champion Feed"}
			msg.WebhookID = "hook-foreign"
		}
		out = append(out, msg)
	}
	return out, nil
}

// b09BotID is the rig bot's own user id.
const b09BotID = "bot"

// OwnsMessage: the rig's bot wrote it as itself (feed_owner.go). ownIDUnknown is a bot that does
// not know its own id yet.
func (h *b09Handle) OwnsMessage(_ string, msg *discordgo.Message) (owned, known bool) {
	h.w.mu.Lock()
	unknown := h.w.ownIDUnknown
	h.w.mu.Unlock()
	if unknown {
		return false, false
	}
	return msg != nil && msg.WebhookID == "" && msg.Author != nil && msg.Author.ID == b09BotID, true
}

func newB09World() *b09World {
	w := &b09World{byNonce: map[string]*b09Post{}, hold: map[int]chan struct{}{}, held: make(chan int, 64),
		journal: newMemJournal(), recordHeld: make(chan struct{}, 8), claimHeld: make(chan struct{}, 8), store: newB09Store()}
	w.store.owed = w.journal // the owed rows live in the same database as the journal
	return w
}

// holdSend makes the n-th send (counted from the world's start) wait. The returned func lets it go.
func (w *b09World) holdSend(n int) (release func()) {
	gate := make(chan struct{})
	w.mu.Lock()
	w.hold[n] = gate
	w.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { close(gate) }) }
}

func (w *b09World) sendCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sends
}

// visible is the titles currently shown in channel, oldest first.
func (w *b09World) visible(channel string) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, p := range w.posts {
		if p.channel == channel && !p.deleted {
			out = append(out, p.titles...)
		}
	}
	return out
}

// b09Handle is one process's connection to Discord.
type b09Handle struct {
	w    *b09World
	dead *atomic.Bool
}

func (h *b09Handle) ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	return h.ChannelMessageSendNonce(channelID, data, "")
}

// ChannelMessageSendNonce is Discord's enforced nonce: a create whose nonce already made a
// message returns that message.
func (h *b09Handle) ChannelMessageSendNonce(channelID string, data *discordgo.MessageSend, nonce string) (*discordgo.Message, error) {
	w := h.w
	titles := make([]string, len(data.Embeds))
	for i, e := range data.Embeds {
		titles[i] = e.Title
	}
	w.mu.Lock()
	w.sends++
	n := w.sends
	w.sendNonces = append(w.sendNonces, nonce)
	gate := w.hold[n]
	var ifGate chan struct{}
	if w.holdIf != nil && w.holdIf(titles) {
		ifGate = w.sendGate
	}
	w.mu.Unlock()
	if gate != nil {
		w.held <- n
		<-gate
	}
	if ifGate != nil {
		w.sendHeld <- struct{}{}
		<-ifGate
	}
	if h.dead.Load() {
		return nil, errB09Dead // a killed process sends nothing
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	var v b09Verdict
	if w.script != nil {
		v = w.script(n, channelID, titles)
	}
	switch v.kind {
	case b09Timeout:
		return nil, errB09NoReply
	case b09RateLimited:
		return nil, restErr(429, 0, v.retryAfter)
	case b09Forbidden:
		return nil, restErr(403, discordCodeMissingPermission, "")
	case b09Gone:
		return nil, restErr(404, discordCodeUnknownChannel, "")
	case b09Rejected:
		return nil, restErr(400, 50035, "")
	}
	post := w.byNonce[nonce]
	if post == nil || nonce == "" {
		post = &b09Post{id: "msg-" + strconv.Itoa(len(w.posts)+1), channel: channelID, nonce: nonce, titles: titles, at: time.Now()}
		w.posts = append(w.posts, post)
		if nonce != "" {
			w.byNonce[nonce] = post
		}
	}
	if v.kind == b09LostReply {
		return nil, errB09NoReply
	}
	post.confirmed = true
	embeds := make([]*discordgo.MessageEmbed, len(post.titles))
	for i, title := range post.titles {
		embeds[i] = &discordgo.MessageEmbed{Title: w.shownAs(title)}
	}
	return &discordgo.Message{ID: post.id, ChannelID: post.channel, Embeds: embeds, Author: &discordgo.User{ID: b09BotID, Bot: true}}, nil
}

func (h *b09Handle) remove(ids []string) error {
	if h.dead.Load() {
		return errB09Dead
	}
	w := h.w
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deletes++
	if w.deleteErr != nil {
		if err := w.deleteErr(); err != nil {
			return err
		}
	}
	for _, p := range w.posts {
		for _, id := range ids {
			if p.id == id {
				p.deleted = true
			}
		}
	}
	return nil
}

func (h *b09Handle) ChannelMessagesBulkDelete(_ string, ids []string, _ ...discordgo.RequestOption) error {
	return h.remove(ids)
}

func (h *b09Handle) ChannelMessageDelete(_, id string, _ ...discordgo.RequestOption) error {
	return h.remove([]string{id})
}

// b09Journal is one process's connection to the feed journal.
type b09Journal struct {
	w    *b09World
	dead *atomic.Bool
	// afterClaim runs right after a card's claim committed, before the feed queues the card.
	afterClaim func(title string)
}

func (j *b09Journal) Record(ctx context.Context, key string, cards []repository.FeedCard) error {
	j.w.mu.Lock()
	gate := j.w.recordGate
	j.w.mu.Unlock()
	if gate != nil {
		j.w.recordHeld <- struct{}{}
		<-gate
	}
	if j.dead.Load() {
		return errB09Dead
	}
	return j.w.journal.Record(ctx, key, cards)
}

// RecordClaim and SettleOwed make the journal a FeedClaimJournal, as the repository is. The
// intent write of a card with an owed row is this one, so the Record gate holds it too.
func (j *b09Journal) RecordClaim(ctx context.Context, key string, card repository.FeedCard) (bool, error) {
	j.w.mu.Lock()
	gate, claimGate := j.w.recordGate, j.w.claimGate
	j.w.mu.Unlock()
	if gate != nil {
		j.w.recordHeld <- struct{}{}
		<-gate
	}
	if claimGate != nil && !j.dead.Load() { // a killed process reaches no database: it is not a claimer
		j.w.claimHeld <- struct{}{}
		<-claimGate
	}
	if j.dead.Load() {
		return false, errB09Dead
	}
	claimed, err := j.w.journal.RecordClaim(ctx, key, card)
	if err == nil && claimed && j.afterClaim != nil {
		var e struct{ Title string }
		_ = json.Unmarshal(card.Embed, &e)
		j.afterClaim(e.Title)
	}
	return claimed, err
}

// RecordAttempt and ReleaseAttempt make the journal a FeedAttemptJournal, as the repository is.
func (j *b09Journal) RecordAttempt(ctx context.Context, key string, a repository.FeedAttempt, takeover bool) (bool, error) {
	if j.dead.Load() {
		return false, errB09Dead
	}
	return j.w.journal.RecordAttempt(ctx, key, a, takeover)
}

func (j *b09Journal) ReleaseAttempt(ctx context.Context, key, attemptNonce string, except []string) error {
	if j.dead.Load() {
		return errB09Dead
	}
	return j.w.journal.ReleaseAttempt(ctx, key, attemptNonce, except)
}

func (j *b09Journal) SettleOwed(ctx context.Context, key repository.OwedCardKey) (bool, error) {
	if j.dead.Load() {
		return false, errB09Dead
	}
	return j.w.journal.SettleOwed(ctx, key)
}

func (j *b09Journal) MarkPosted(ctx context.Context, key, nonce, ch, id string, at time.Time) error {
	if j.dead.Load() {
		return errB09Dead
	}
	return j.w.journal.MarkPosted(ctx, key, nonce, ch, id, at)
}

func (j *b09Journal) MarkRemoved(ctx context.Context, key string, ids []string, at time.Time) error {
	if j.dead.Load() {
		return errB09Dead
	}
	return j.w.journal.MarkRemoved(ctx, key, ids, at)
}

func (j *b09Journal) MarkDropped(ctx context.Context, key string, nonces []string, reason string, at time.Time) error {
	if j.dead.Load() {
		return errB09Dead
	}
	return j.w.journal.MarkDropped(ctx, key, nonces, reason, at)
}

func (j *b09Journal) Open(ctx context.Context, key string) ([]repository.FeedCard, error) {
	if j.dead.Load() {
		return nil, errB09Dead
	}
	cards, err := j.w.journal.Open(ctx, key)
	j.w.mu.Lock()
	gate := j.w.openGate
	j.w.mu.Unlock()
	if gate != nil {
		j.w.openHeld <- struct{}{}
		<-gate
	}
	return cards, err
}

func (j *b09Journal) Purge(context.Context, time.Time) (int64, error) { return 0, nil }

// b09Store is the database of the rig: one row per durable key, the victim death written with
// it, and a count of how often each kill's rewards ran.
type b09Store struct {
	mu         sync.Mutex
	byKey      map[string]string // durable key -> event id
	committed  []string          // event ids in commit order
	deaths     map[string]int    // event id -> victim deaths written
	rewards    map[string]int    // event id -> times the post-kill work ran
	duplicates int
	next       int64
	// holdCommit makes the insert of that event id wait; held announces it.
	holdCommit map[string]chan struct{}
	held       chan string
	// owed is where the insert writes the event's owed card row, in the same step as the event
	// (the journal's database). rebuilds counts the read-only card rebuilds per event id.
	owed     *memJournal
	rebuilds map[string]int
}

func newB09Store() *b09Store {
	return &b09Store{byKey: map[string]string{}, deaths: map[string]int{}, rewards: map[string]int{}, holdCommit: map[string]chan struct{}{}, held: make(chan string, 8)}
}

func (s *b09Store) UpsertPlayer(context.Context, int64, string, string, time.Time) (int64, error) {
	return 1, nil
}

func (s *b09Store) InsertKill(ctx context.Context, k repository.KillRecord) error {
	_, err := s.InsertKillReturning(ctx, k)
	return err
}

func (s *b09Store) InsertKillReturning(_ context.Context, k repository.KillRecord) (int64, error) {
	id := k.WeaponRaw
	s.mu.Lock()
	gate := s.holdCommit[id]
	s.mu.Unlock()
	if gate != nil {
		s.held <- id
		<-gate
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.byKey[k.Fingerprint]; ok {
		s.duplicates++
		return 0, repository.ErrDuplicate
	}
	s.byKey[k.Fingerprint] = id
	s.committed = append(s.committed, id)
	s.deaths[id]++ // the PvP victim death is written with the kill
	s.next++
	if len(k.OwedCard) > 0 && s.owed != nil {
		// ... and so is the card the kill owes (the insert's own statement, repository.KillRepository).
		s.owed.putOwed(repository.OwedCardKey{GuildID: k.GuildID, Kind: repository.OwedCardKill, Ref: k.Fingerprint}, k.ServerID, k.OwedCard)
	}
	return s.next, nil
}

// InsertKillIdentified makes the store a killfeed.IdentifiedKillStore, the insert that carries
// the owed card.
func (s *b09Store) InsertKillIdentified(ctx context.Context, k repository.KillRecord) (int64, string, error) {
	id, err := s.InsertKillReturning(ctx, k)
	return id, k.Fingerprint, err
}

// b09ProcStore is one process's connection to the store: a killed process writes and reads
// nothing more, and none of the kill's work runs in it.
type b09ProcStore struct {
	*b09Store
	p *b09Proc
}

func (s b09ProcStore) ProcessPersistedKill(ctx context.Context, id int64, k repository.KillRecord, ev *killfeed.Event) {
	if s.p.beforeRewards != nil {
		s.p.beforeRewards(k.WeaponRaw)
	}
	if s.p.dead.Load() {
		return
	}
	s.b09Store.ProcessPersistedKill(ctx, id, k, ev)
}

func (s b09ProcStore) OwedCards(_ context.Context, guildID, serverID int64, minAge time.Duration, limit int) ([]repository.OwedCard, error) {
	if s.p.dead.Load() {
		return nil, errB09Dead
	}
	return s.owed.owedCards(guildID, serverID, minAge, limit), nil
}

func (s b09ProcStore) SettleOwedCard(ctx context.Context, key repository.OwedCardKey) error {
	if s.p.dead.Load() {
		return errB09Dead
	}
	_, err := s.owed.SettleOwed(ctx, key)
	return err
}

// RebuildKillCard is the read-only rebuild: it finds the stored kill and counts the rebuild.
func (s b09ProcStore) RebuildKillCard(_ context.Context, key repository.OwedCardKey, ev *killfeed.Event) (bool, error) {
	if s.p.dead.Load() {
		return false, errB09Dead
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.byKey[key.Ref]
	if !ok {
		return false, nil
	}
	if s.rebuilds == nil {
		s.rebuilds = map[string]int{}
	}
	s.rebuilds[id]++
	return true, nil
}

func (s *b09Store) InsertDeath(context.Context, repository.DeathRecord) error { return nil }

// ProcessPersistedKill stands for every award of a kill (ranked, streak, bounty, event points).
func (s *b09Store) ProcessPersistedKill(_ context.Context, _ int64, k repository.KillRecord, _ *killfeed.Event) {
	s.mu.Lock()
	s.rewards[k.WeaponRaw]++
	s.mu.Unlock()
}

func (s *b09Store) holdCommitOf(id string) (release func()) {
	gate := make(chan struct{})
	s.mu.Lock()
	s.holdCommit[id] = gate
	s.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { close(gate) }) }
}

func (s *b09Store) stored() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.committed...)
}

// b09Proc is one bot process's worker for one server.
type b09Proc struct {
	t        *testing.T
	w        *b09World
	mode     string
	serverID int64
	channel  string
	key      string
	dead     atomic.Bool
	feed     *RotatingFeed
	pq       *killfeed.PersistenceQueue
	// beforeCard runs on the queue's goroutine after the commit and the rewards, before the
	// card is handed to the feed. beforeRewards runs after the commit, before the rewards.
	beforeCard    func(id string)
	beforeRewards func(id string)
	journal       *b09Journal

	cancelWorker, stopFeeds context.CancelFunc
	feedDone, queueDone     chan struct{}
	stopOnce                sync.Once
}

const b09Server = 101

// start runs a worker in mode on the world. maxItems is the display limit.
func (w *b09World) start(t *testing.T, mode string, maxItems int) *b09Proc {
	t.Helper()
	return w.startServer(t, mode, maxItems, b09Server, "chan-"+strconv.Itoa(b09Server))
}

// startServer is start for any server and destination: channel is where the server's kill cards
// go, "" for a server with no destination. Several servers may share one world (one Discord, one
// store, one journal), which is how the hardening fixtures put servers side by side.
func (w *b09World) startServer(t *testing.T, mode string, maxItems int, serverID int64, channel string) *b09Proc {
	t.Helper()
	p := &b09Proc{t: t, w: w, mode: mode, serverID: serverID, channel: channel, key: "KILLFEED:" + strconv.FormatInt(serverID, 10)}
	api := &b09Handle{w: w, dead: &p.dead}
	p.feed = NewRotatingFeed(api, nil, "", func(*GuildSetup) string { return "" }, time.Hour, maxItems)
	p.feed.SetRouteChannelResolver(func() string { return p.channel })
	p.feed.SetMode(mode)
	if w.cardsPerMessage > 0 {
		p.feed.SetMaxCardsPerMessage(w.cardsPerMessage)
	}
	// As in production (internal/app.runServerWorker): the journal is attached in both modes.
	p.journal = &b09Journal{w: w, dead: &p.dead}
	p.feed.SetJournal(p.journal, p.key)
	if w.rotatingJournalOff {
		p.feed.SetRotatingJournal(false)
	}
	p.feed.SetDeliveryScope(Deliveries.Activate(p.serverID))
	store := b09ProcStore{b09Store: w.store, p: p}
	p.pq = killfeed.NewPersistenceQueueWithServerID(store, 1, p.serverID, "svc")
	p.pq.SetKillPostProcessor(store)
	if !w.cardRecoveryOff && p.feed.ClaimsOwedCards() {
		// As in production (runServerWorker): the owed-card record is on when the feeds record.
		// No waiting age here: a rig process is "killed" by a flag, so nothing of it is in flight.
		minAge := time.Nanosecond
		if w.recoveryMinAge > 0 {
			minAge = w.recoveryMinAge
		}
		p.pq.SetCardRecovery(killfeed.CardRecoveryConfig{Window: feedReplayWindow, MinAge: minAge, OnExpired: func(string) {
			Deliveries.RecordOwedExpired(p.serverID, "KILLFEED")
		}})
	}
	p.pq.SetKillPersistedHook(func(ev *killfeed.Event) {
		if p.beforeCard != nil {
			p.beforeCard(ev.Weapon)
		}
		// As KillfeedPublisher.PublishKill: the feed's answer goes back on the event.
		ev.CardHandoff = p.feed.EnqueueCard(&discordgo.MessageEmbed{Title: ev.Weapon}, killfeed.TimingOf(ev), CardIntentOf(ev))
	})
	workerCtx, cancelWorker := context.WithCancel(context.Background())
	feedCtx, stopFeeds := context.WithCancel(context.WithoutCancel(workerCtx))
	p.cancelWorker, p.stopFeeds = cancelWorker, stopFeeds
	p.feedDone, p.queueDone = make(chan struct{}), make(chan struct{})
	w.mu.Lock()
	gated := w.openGate != nil || w.recordGate != nil || w.claimGate != nil
	w.mu.Unlock()
	go func() { defer close(p.feedDone); p.feed.Run(feedCtx) }()
	if !gated {
		// The feed has read its journal before the test goes on: what a test then does to the
		// journal (an outage, a second process) meets a started feed, not one that may or may
		// not have started yet. (TestPH04JournalOutageIsExplicitAndRecovers failed 1 run in 14
		// on main when its outage began before the feed's first read and was counted twice.)
		// A test that holds the journal with a gate decides the order itself.
		b09Recv(t, "the feed to start", p.feed.Started())
	}
	go func() { defer close(p.queueDone); p.pq.Run(workerCtx) }()
	if !gated && p.pq.CardRecovery().Enabled {
		// Its first look at the owed cards is over too. The rig has no waiting age, so a look that
		// ran late could claim a card another process had just stored and was about to record:
		// that process's feed then gets no card and no wake, and with the retry timer off
		// (b09Setup) whatever it still held waited forever
		// (TestP2OverlappingGroupsUnderOneNonceLoseNoCard on main CI; 4 runs in 24,000).
		b09Await(t, "the queue's first look at the owed cards", func() bool { return p.pq.CardRecovery().Looks >= 1 })
	}
	// A test that fails, or a killed process, must not leave goroutines writing to the ledger
	// after the test has given it back.
	t.Cleanup(func() {
		w.mu.Lock()
		for _, gate := range w.hold {
			select {
			case <-gate:
			default:
				close(gate)
			}
		}
		w.hold = map[int]chan struct{}{}
		if w.recordGate != nil {
			select {
			case <-w.recordGate:
			default:
				close(w.recordGate)
			}
		}
		if w.claimGate != nil {
			select {
			case <-w.claimGate:
			default:
				close(w.claimGate)
			}
		}
		for _, gate := range []chan struct{}{w.openGate, w.sendGate, w.readGate} {
			if gate != nil {
				select {
				case <-gate:
				default:
					close(gate)
				}
			}
		}
		w.openGate, w.readGate, w.holdIf = nil, nil, nil
		w.mu.Unlock()
		w.store.mu.Lock()
		for _, gate := range w.store.holdCommit {
			select {
			case <-gate:
			default:
				close(gate)
			}
		}
		w.store.holdCommit = map[string]chan struct{}{}
		w.store.mu.Unlock()
		cancelWorker()
		p.pq.Close()
		stopFeeds()
		<-p.feedDone
	})
	return p
}

func b09ID(n int) string { return fmt.Sprintf("ev-%04d", n) }

func b09Kill(id string) *killfeed.Event {
	return &killfeed.Event{Type: killfeed.EventPlayerKill, Timestamp: time.Date(2026, 9, 21, 12, 0, 0, 0, time.UTC), Weapon: id,
		Killer: &killfeed.PlayerRef{ID: "killer", Name: "Killer"}, Victim: &killfeed.PlayerRef{ID: "victim-" + id, Name: "Victim"}}
}

// accept hands one event to the queue as the engine does, and waits for its answer.
func (p *b09Proc) accept(id string) error {
	return p.pq.EnqueueAndWait(context.Background(), b09Kill(id))
}

func (p *b09Proc) acceptAll(from, to int) {
	p.t.Helper()
	for n := from; n <= to; n++ {
		if err := p.accept(b09ID(n)); err != nil {
			p.t.Fatalf("%s: %v", b09ID(n), err)
		}
	}
}

// stop is the graceful stop in the worker's order: intake has ended, the queue drains, and
// only then do the feeds make their final flush.
func (p *b09Proc) stop() {
	p.stopOnce.Do(func() {
		p.cancelWorker()
		p.pq.Close()
		<-p.queueDone
		p.stopFeeds()
		<-p.feedDone
	})
}

// kill is a forced termination: from now this process writes nothing anywhere - no send, no
// journal row. Its goroutines are left where they are (the test's cleanup collects them).
func (p *b09Proc) kill() { p.dead.Store(true) }

func b09Await(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		runtime.Gosched()
	}
}

func b09Recv[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// b09Setup gives a test its own ledger and takes real waiting out of the feed: no coalescing
// pause, no retry timer, and deliver's backoff and Retry-After waits are recorded, not slept.
func b09Setup(t *testing.T) (slept *[]time.Duration) {
	t.Helper()
	freshLedger(t)
	noFaultPause(t)
	oldWindow, oldSleep := feedCoalesceWindow, deliverySleep
	var mu sync.Mutex
	var waits []time.Duration
	feedCoalesceWindow = 0
	deliverySleep = func(d time.Duration) { mu.Lock(); waits = append(waits, d); mu.Unlock() }
	t.Cleanup(func() { feedCoalesceWindow, deliverySleep = oldWindow, oldSleep })
	return &waits
}

// b09Outcome is the reconciliation of one run: every accepted (stored) event in exactly one
// state, and the things that must be zero.
type b09Outcome struct {
	Accepted int
	// Event by event.
	Posted    []string // stored, in the channel, and the bot knows
	Waiting   []string // stored, not in the channel, journalled for the next start
	Expired   []string // stored, journalled, too old to replay at restart (marked STALE_AFTER_RESTART)
	FailedRow []string // stored, journalled, given up: refused by Discord, backlog overflow, unreadable
	Ambiguous []string // stored, in the channel, but no process ever received Discord's reply
	// By count: a card that only ever lived in memory leaves a counter, not a record.
	Hidden      int      // the display limit of a rotating cycle
	Counted     int      // dropped or unrouted, counted in the ledger
	Unexplained []string // stored and none of the above: must be empty

	DuplicatePosts   int // an event in the channel more than once
	WrongChannel     int
	DuplicateRewards int
	ExtraDeaths      int
	NotStored        int // a card for an event the store does not have
}

func (o b09Outcome) String() string {
	return fmt.Sprintf("accepted %d = posted %d + waiting(journalled) %d + hidden(capped) %d + expired %d + failed(counted) %d + ambiguous %d; unexplained %d; duplicate posts %d, wrong channel %d, duplicate rewards %d, extra deaths %d, cards without a stored event %d",
		o.Accepted, len(o.Posted), len(o.Waiting), o.Hidden, len(o.Expired), len(o.FailedRow)+o.Counted, len(o.Ambiguous), len(o.Unexplained),
		o.DuplicatePosts, o.WrongChannel, o.DuplicateRewards, o.ExtraDeaths, o.NotStored)
}

// clean reports whether the run reconciles: nothing unexplained and none of the forbidden things.
func (o b09Outcome) clean() bool {
	return len(o.Unexplained) == 0 && o.DuplicatePosts == 0 && o.WrongChannel == 0 && o.DuplicateRewards == 0 && o.ExtraDeaths == 0 && o.NotStored == 0
}

// b09Counters is the part of the ledger the reconciliation reads. since lets a test leave out
// what a killed process had counted: its memory died with it.
type b09Counters struct{ Hidden, Dropped, Unrouted int64 }

func b09Ledger() b09Counters {
	var c b09Counters
	// SnapshotAll: the totals stay when a worker run ends (SnapshotServer shows the current run only).
	for _, r := range Deliveries.SnapshotAll() {
		if r.Route == "KILLFEED" && r.ServerID == b09Server {
			c = b09Counters{Hidden: r.Hidden, Dropped: r.Dropped, Unrouted: r.Unrouted}
		}
	}
	return c
}

func (c b09Counters) since(old b09Counters) b09Counters {
	return b09Counters{Hidden: c.Hidden - old.Hidden, Dropped: c.Dropped - old.Dropped, Unrouted: c.Unrouted - old.Unrouted}
}

// reconcile follows every stored event to where it ended. channel is where this server's cards
// belong; counted is what the living processes' ledger says about cards that left no record.
func (w *b09World) reconcile(channel, journalKey string, counted b09Counters) (out b09Outcome) {
	stored := w.store.stored()
	out = b09Outcome{Accepted: len(stored)}
	isStored := map[string]bool{}
	for _, id := range stored {
		isStored[id] = true
	}
	w.store.mu.Lock()
	for _, id := range stored {
		if w.store.rewards[id] > 1 {
			out.DuplicateRewards += w.store.rewards[id] - 1
		}
		if w.store.deaths[id] > 1 {
			out.ExtraDeaths += w.store.deaths[id] - 1
		}
	}
	w.store.mu.Unlock()

	type seen struct {
		posts     int
		confirmed bool
	}
	inChannel := map[string]*seen{}
	// A message the bot found in the channel and recorded under its card (PH05) is known to the
	// bot although no process ever received the reply to its create.
	recorded := map[string]bool{}
	w.journal.mu.Lock()
	for _, r := range w.journal.rows[journalKey] {
		if r.card.MessageID != "" {
			recorded[r.card.MessageID] = true
		}
	}
	w.journal.mu.Unlock()
	w.mu.Lock()
	for _, p := range w.posts {
		if recorded[p.id] {
			p.confirmed = true
		}
		for _, title := range p.titles {
			s := inChannel[title]
			if s == nil {
				s = &seen{}
				inChannel[title] = s
			}
			s.posts++
			s.confirmed = s.confirmed || p.confirmed
			if p.channel != channel {
				out.WrongChannel++
			}
			if !isStored[title] {
				out.NotStored++
			}
		}
	}
	w.mu.Unlock()
	for _, s := range inChannel {
		if s.posts > 1 {
			out.DuplicatePosts += s.posts - 1
		}
	}

	type row struct {
		open    bool
		dropped string
	}
	// Cards a rotating cycle left unposted on purpose have a closed journal row saying so
	// (PH04); before, they left only a count.
	hiddenRows, unroutedRows := 0, 0
	journal := map[string]row{}
	w.journal.mu.Lock()
	for _, r := range w.journal.rows[journalKey] {
		var e discordgo.MessageEmbed
		if json.Unmarshal(r.card.Embed, &e) != nil {
			continue
		}
		journal[e.Title] = row{open: !r.dropped && r.card.MessageID == "", dropped: r.reason}
	}
	w.journal.mu.Unlock()

	var memoryOnly []string
	for _, id := range stored {
		s, j := inChannel[id], journal[id]
		switch {
		case s != nil && s.confirmed:
			out.Posted = append(out.Posted, id)
		case s != nil:
			out.Ambiguous = append(out.Ambiguous, id)
		case j.dropped == dropStaleAfterRestart:
			out.Expired = append(out.Expired, id)
		case j.dropped == dropHiddenByDisplayCap:
			hiddenRows++
		case j.dropped == dropUnrouted:
			unroutedRows++
		case j.dropped != "":
			out.FailedRow = append(out.FailedRow, id)
		case j.open:
			out.Waiting = append(out.Waiting, id)
		default:
			memoryOnly = append(memoryOnly, id)
		}
	}
	// A card dropped from a journalled backlog is counted in the ledger too; the journal row
	// already explains it.
	explained := int(counted.Hidden+counted.Dropped+counted.Unrouted) - len(out.FailedRow) - len(out.Expired) - hiddenRows - unroutedRows
	if explained < 0 {
		explained = 0
	}
	defer func() {
		out.Hidden += hiddenRows
		out.Counted += unroutedRows
	}()
	sort.Strings(memoryOnly)
	if explained >= len(memoryOnly) {
		out.Hidden = max(int(counted.Hidden)-hiddenRows, 0)
		if out.Hidden > len(memoryOnly) {
			out.Hidden = len(memoryOnly)
		}
		out.Counted = len(memoryOnly) - out.Hidden
	} else {
		out.Hidden = max(int(counted.Hidden)-hiddenRows, 0)
		if out.Hidden > explained {
			out.Hidden = explained
		}
		out.Counted = explained - out.Hidden
		out.Unexplained = memoryOnly[explained:]
	}
	return out
}

// b09IDs is the event ids from..to, in order.
func b09IDs(from, to int) []string {
	out := make([]string, 0, to-from+1)
	for n := from; n <= to; n++ {
		out = append(out, b09ID(n))
	}
	return out
}

// effects is how often each stored kill's rewards ran and how many deaths it wrote.
func (s *b09Store) effects() (rewards, deaths map[string]int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rewards, deaths = map[string]int{}, map[string]int{}
	for _, id := range s.committed {
		rewards[id], deaths[id] = s.rewards[id], s.deaths[id]
	}
	return rewards, deaths
}

func (s *b09Store) rebuildsOf(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rebuilds[id]
}

// postCount is the messages Discord has created. (sendCount also counts the requests a killed
// process still attempts, which never reach Discord.)
func (w *b09World) postCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.posts)
}

// postedIn is the titles of every message ever created in channel, oldest first, whether or not
// a later rotating cycle took the message down again.
func (w *b09World) postedIn(channel string) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, p := range w.posts {
		if p.channel == channel {
			out = append(out, p.titles...)
		}
	}
	return out
}
