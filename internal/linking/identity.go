package linking

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Account Link 2.0 (docs/ACCOUNT_LINK.md). Identity is the guided way to link: the member enters
// their name and is linked once that player has played on the server long enough (LinkPlayed). A
// player who is linked to someone else only moves when staff approve it. player_links stays the one
// record of who is who.
//
// The in-game check with gestures (Start, Observe, Challenge) is not offered to members since
// 2026-12-28: the owner found it too much to ask. Checks already running still finish.

const (
	PlatformPlayStation = "PLAYSTATION"
	PlatformXbox        = "XBOX"
)

// How a link was proven (player_links.verification_method). "" is a link by name and playtime.
const (
	MethodInGame   = "IN_GAME"
	MethodStaff    = "STAFF"
	MethodPassport = "PASSPORT"
)

const (
	ChallengeOpen      = "OPEN"
	ChallengePassed    = "PASSED"
	ChallengeFailed    = "FAILED"
	ChallengeExpired   = "EXPIRED"
	ChallengeCancelled = "CANCELLED"

	ReviewOpen      = "OPEN"
	ReviewApproved  = "APPROVED"
	ReviewDenied    = "DENIED"
	ReviewCancelled = "CANCELLED"
	ReviewVerify    = "VERIFY"
	ReviewRecover   = "RECOVER"

	SyncNickname   = "NICKNAME"
	SyncRoleRemove = "ROLE_REMOVE"
	SyncPending    = "PENDING"
	SyncDone       = "DONE"
	SyncFailed     = "FAILED"
	SyncSkipped    = "SKIPPED"
)

// The rules of the in-game check. With four gestures out of sixteen there are 43,680 orders, a
// check fails after five wrong ones, and each must follow the last within StepWindow: a player who
// happens to use gestures while someone else claims their name does not pass it by accident.
const (
	ChallengeSteps    = 4
	ChallengeFor      = 14 * time.Minute // Discord lets a private message be edited for 15
	ChallengeMaxWrong = 5
	StepWindow        = 5 * time.Minute
	// ClockTolerance allows for the game server's clock being behind Champion's.
	ClockTolerance = 30 * time.Second
	// LogGrace is how long after a check ended a gesture made in time may still arrive. The host
	// usually publishes the log every 5 minutes, but VENDETTA's lines were seen to arrive 31 minutes
	// late (2026-12-27). It does not give the player more time: a gesture counts by when it was made.
	LogGrace = 60 * time.Minute

	ChallengesPerHour   = 6 // per member
	ChallengesPerPlayer = 5 // per member and player, per day
	ChangesPerDay       = 2 // different players one member may link in a day
	LookupsPerWindow    = 10
	LookupWindow        = 10 * time.Minute

	// PassportFor is how long a proven identity is accepted elsewhere without a new check.
	PassportFor = 365 * 24 * time.Hour

	identitySyncAttempts = 8
	identitySyncEvery    = 5 * time.Minute
)

var (
	ErrTooManyTries       = errors.New("too many tries")
	ErrTooManyChanges     = errors.New("too many identity changes")
	ErrReviewOpen         = errors.New("a request is already waiting for staff")
	ErrReviewClosed       = errors.New("the request was already answered")
	ErrOwnReview          = errors.New("staff cannot approve their own request")
	ErrPassportNotUsable  = errors.New("passport not usable here")
	ErrGuidedLink         = errors.New("linking here needs an ownership check")
	ErrNicknameNotAllowed = errors.New("champion may not rename this member")
)

// WrongPlatformError means the name exists, on the other platform.
type WrongPlatformError struct{ Other string }

func (e *WrongPlatformError) Error() string { return "player is on " + e.Other }
func (e *WrongPlatformError) Unwrap() error { return ErrPlayerNotFound }

// Gesture is one step of the in-game check: the action name the game logs, and what players call it.
type Gesture struct{ Action, Label, Icon string }

// Gestures are harmless, in every platform's gesture wheel, possible while standing, and logged by
// the game under these names (docs/ACCOUNT_LINK.md lists the source). Never add suicide or
// surrender.
var Gestures = []Gesture{
	{"EmoteGreeting", "Greeting (wave)", "👋"}, {"EmoteHeart", "Heart", "❤️"}, {"EmoteThumb", "Thumbs up", "👍"},
	{"EmoteThumbDown", "Thumbs down", "👎"}, {"EmoteSalute", "Salute", "🫡"}, {"EmoteTimeout", "Timeout", "⏸️"},
	{"EmoteFacepalm", "Facepalm", "🤦"}, {"EmoteClap", "Clap", "👏"}, {"EmoteDance", "Dance", "🕺"},
	{"EmotePoint", "Point", "👉"}, {"EmoteSilent", "Silence", "🤫"}, {"EmoteWatching", "Watching you", "👀"},
	{"EmoteHold", "Hold", "✊"}, {"EmoteListening", "Listening", "👂"}, {"EmoteLookAtMe", "Look at me", "🫵"},
	{"EmoteMove", "Move", "➡️"},
}

// GestureFor is the gesture of a logged action name.
func GestureFor(action string) (Gesture, bool) {
	for _, g := range Gestures {
		if g.Action == action {
			return g, true
		}
	}
	return Gesture{}, false
}

func pickSteps(n int) ([]string, error) {
	pool := append([]Gesture(nil), Gestures...)
	out := make([]string, 0, n)
	for len(out) < n {
		i, err := rand.Int(rand.Reader, big.NewInt(int64(len(pool))))
		if err != nil {
			return nil, err
		}
		k := int(i.Int64())
		out = append(out, pool[k].Action)
		pool = append(pool[:k], pool[k+1:]...)
	}
	return out, nil
}

// IdentityPlayer is a player a name was matched to.
type IdentityPlayer struct {
	PlayerID  int64
	Gamertag  string
	Platforms []string // of the servers the player was seen on; empty = not recorded
	LastSeen  *time.Time
	// HolderID is the Discord user with a verified link to the player ("" = free). Never show it.
	HolderID string
}

type Challenge struct {
	ID            int64
	GuildID       int64
	DiscordUserID string
	PlayerID      int64
	Gamertag      string
	Platform      string
	Steps         []string
	StepIndex     int
	Wrong         int
	Status        string
	CreatedAt     time.Time
	ExpiresAt     time.Time
	LastStepAt    *time.Time
}

// Usable reports whether the member can still do the check now.
func (c *Challenge) Usable(now time.Time) bool {
	return c != nil && c.Status == ChallengeOpen && now.Before(c.ExpiresAt)
}

// Waiting: the time to make the gestures is over, but the log lines of that time may still arrive.
func (c *Challenge) Waiting(now time.Time) bool {
	return c != nil && c.Status == ChallengeOpen && !now.Before(c.ExpiresAt) && now.Before(c.ExpiresAt.Add(LogGrace))
}

// Lapsed: the check ended without passing, including one no late line can complete any more.
func (c *Challenge) Lapsed(now time.Time) bool {
	return c != nil && (c.Status == ChallengeFailed || c.Status == ChallengeExpired || c.Status == ChallengeOpen && !now.Before(c.ExpiresAt.Add(LogGrace)))
}

// Advance applies one logged gesture and reports whether anything changed. It is the whole rule of
// the check, without a clock or a database, so it can be tested on its own.
func (c *Challenge) Advance(emote string, at time.Time) bool {
	switch {
	case c.Status != ChallengeOpen || at.Before(c.CreatedAt.Add(-ClockTolerance)):
		return false // made before the check existed
	case at.After(c.ExpiresAt):
		c.Status = ChallengeExpired
		return true
	case c.LastStepAt != nil && !at.After(*c.LastStepAt):
		return false // the same line read again, or an older one
	case c.StepIndex > 0 && emote == c.Steps[c.StepIndex-1]:
		return false // the finished step once more: harmless, and players do it
	}
	late := c.StepIndex > 0 && c.LastStepAt != nil && at.Sub(*c.LastStepAt) > StepWindow
	c.LastStepAt = &at
	if !late && emote == c.Steps[c.StepIndex] {
		c.StepIndex++
		if c.StepIndex == len(c.Steps) {
			c.Status = ChallengePassed
		}
		return true
	}
	c.StepIndex = 0
	if emote == c.Steps[0] {
		c.StepIndex = 1
	}
	c.Wrong++
	if c.Wrong >= ChallengeMaxWrong {
		c.Status = ChallengeFailed
	}
	return true
}

type Review struct {
	ID            int64
	GuildID       int64
	ServerID      int64
	DiscordUserID string
	PlayerID      int64
	Gamertag      string
	Platform      string
	Kind          string
	Proven        bool
	HolderID      string
	Status        string
	DecidedBy     string
	CreatedAt     time.Time
}

// Passport is an identity the member proved in another community, as it applies to this one.
type Passport struct {
	ID             int64
	Platform       string
	Gamertag       string
	OrganizationID int64
	VerifiedAt     time.Time
	// PlayerID is the same player on this community's records (0 = not seen here yet).
	PlayerID int64
	// Trusted: this community accepts it without a new check.
	Trusted bool
}

// IdentityLink is a member's verified link with what goes with it.
type IdentityLink struct {
	PlayerID   int64
	Gamertag   string
	Platform   string // "" when it was never recorded and cannot be told
	Method     string
	VerifiedAt *time.Time
	RoleSync   string
	Nickname   string // identity_sync_steps status, "" = never tried
}

// Strong reports whether ownership was proven, rather than assumed from a name.
func (l *IdentityLink) Strong() bool { return l != nil && l.Method != "" }

type IdentityEvent struct {
	Event, Method, Gamertag string
	ByStaff                 bool
	At                      time.Time
}

// Overview is where a member stands in one community. At most one of the parts is "current".
type Overview struct {
	Link      *IdentityLink
	Challenge *Challenge
	Review    *Review
	Passports []Passport
}

// EmoteOutcome is what one gesture did to one check.
type EmoteOutcome struct {
	Challenge Challenge
	Linked    bool
	Review    *Review // set when the player belongs to someone else, so staff must decide
}

// IdentityStore is the persistence of Identity. Every method that changes a link is one transaction
// that holds the community's identity lock.
type IdentityStore interface {
	FindIdentityPlayers(ctx context.Context, guildID int64, names []string) ([]IdentityPlayer, error)
	IdentityPlayer(ctx context.Context, guildID, playerID int64) (*IdentityPlayer, error)
	IdentityLink(ctx context.Context, guildID int64, discordUserID string) (*IdentityLink, error)
	LatestChallenge(ctx context.Context, guildID int64, discordUserID string) (*Challenge, error)
	OpenReview(ctx context.Context, guildID int64, discordUserID string) (*Review, error)
	LinkPlayed(ctx context.Context, guildID int64, discordUserID string, playerID int64, platform string) error
	StartChallenge(ctx context.Context, c Challenge) (*Challenge, error)
	CancelChallenge(ctx context.Context, guildID int64, discordUserID string) error
	ApplyEmote(ctx context.Context, guildID, serverID int64, dayzID, emote string, at time.Time) ([]EmoteOutcome, error)
	NoteEmoteLog(ctx context.Context, serverID int64) error
	CreateReview(ctx context.Context, r Review) (*Review, error)
	CancelReview(ctx context.Context, guildID int64, discordUserID string) error
	DecideReview(ctx context.Context, guildID, reviewID int64, staffID string, approve bool) (*Review, error)
	PassportsHere(ctx context.Context, guildID int64, discordUserID string) (list []Passport, organizationID int64, err error)
	UsePassport(ctx context.Context, guildID int64, discordUserID string, p Passport) error
	UnlinkIdentity(ctx context.Context, guildID int64, discordUserID, actorID string) (bool, error)
	RevokePassports(ctx context.Context, discordUserID string) error
	LinkedGuilds(ctx context.Context, discordUserID string) ([]int64, error)
	IdentityEvents(ctx context.Context, guildID int64, discordUserID string, limit int) ([]IdentityEvent, error)
	QueueSync(ctx context.Context, guildID int64, discordUserID string) error
	SyncDue(ctx context.Context, guildID int64, attempts int, every time.Duration, limit int) ([]SyncJob, error)
	MarkSync(ctx context.Context, guildID int64, discordUserID, step, status string) error
}

// SyncJob is one unfinished piece of follow-up work.
type SyncJob struct{ DiscordUserID, Step string }

// RoleRemover takes the Verified role away from a member who is no longer linked. Optional.
type RoleRemover interface {
	RemoveVerifiedRole(ctx context.Context, guildID int64, discordUserID string) error
}

// Gesture observation, as the log pipeline hands it over.
type ObservedEmote struct {
	GuildID, ServerID int64
	DayZID, Emote     string
	At                time.Time
}

// Identity runs the guided link.
type Identity struct {
	store    IdentityStore
	links    *LinkVerificationService
	enabled  func(ctx context.Context, guildID int64) bool
	trustOrg func(organizationID int64) bool
	onChange func(EmoteOutcome)
	now      func() time.Time
	queue    chan ObservedEmote
	finishes chan struct{}

	mu      sync.Mutex
	lookups map[string][]time.Time
	seen    map[int64]bool // servers whose log is known to record gestures
	dropped int64
}

// NewIdentity builds the service. enabled says whether a community uses it; trustOrg whether every
// community accepts the passports of an organization (its own are always accepted).
func NewIdentity(store IdentityStore, links *LinkVerificationService, enabled func(context.Context, int64) bool, trustOrg func(int64) bool) *Identity {
	s := &Identity{store: store, links: links, enabled: enabled, trustOrg: trustOrg, now: time.Now,
		queue: make(chan ObservedEmote, 512), finishes: make(chan struct{}, 4), lookups: map[string][]time.Time{}, seen: map[int64]bool{}}
	if links != nil {
		links.identity = s
	}
	return s
}

// OnChange is called (on the worker, never the log pipeline) after a gesture moved a check on.
func (s *Identity) OnChange(fn func(EmoteOutcome)) { s.onChange = fn }

// Enabled reports whether the community uses the guided link.
func (s *Identity) Enabled(ctx context.Context, guildID int64) bool {
	return s != nil && s.store != nil && s.enabled != nil && s.enabled(ctx, guildID)
}

// --- finding the player ------------------------------------------------------------------------------

var psnRe = regexp.MustCompile(`^[A-Za-z0-9_-]{3,16}$`)

// NormalizeName checks a typed name by its platform's rules and returns the spellings to look for,
// the member's own first.
func NormalizeName(platform, name string) ([]string, error) {
	name = strings.Join(strings.Fields(name), " ")
	if platform == PlatformPlayStation {
		if !psnRe.MatchString(name) {
			return nil, ErrInvalidUsername
		}
		return []string{name}, nil
	}
	if n := len([]rune(name)); platform != PlatformXbox || n < 1 || n > 20 {
		return nil, ErrInvalidUsername
	}
	for _, r := range name {
		if !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsDigit(r) && !strings.ContainsRune(" #'_-", r) {
			return nil, ErrInvalidUsername
		}
	}
	out := []string{name}
	if i := strings.LastIndex(name, "#"); i > 0 { // "Name#1234" is shown as "Name1234" in places
		out = append(out, name[:i]+name[i+1:])
	}
	return out, nil
}

// allowLookup is a small per-member limit, so the form cannot be used to try names in bulk.
func (s *Identity) allowLookup(discordUserID string) bool {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.lookups) > 5000 {
		s.lookups = map[string][]time.Time{}
	}
	var recent []time.Time
	for _, t := range s.lookups[discordUserID] {
		if now.Sub(t) < LookupWindow {
			recent = append(recent, t)
		}
	}
	if len(recent) >= LookupsPerWindow {
		s.lookups[discordUserID] = recent
		return false
	}
	s.lookups[discordUserID] = append(recent, now)
	return true
}

// Find matches a typed name to this community's own player records, most recently seen first.
func (s *Identity) Find(ctx context.Context, guildID int64, discordUserID, platform, name string) ([]IdentityPlayer, error) {
	names, err := NormalizeName(platform, name)
	if err != nil {
		return nil, err
	}
	if !s.allowLookup(discordUserID) {
		return nil, ErrTooManyTries
	}
	all, err := s.store.FindIdentityPlayers(ctx, guildID, names)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrLinkCheckUnavailable, err)
	}
	var out []IdentityPlayer
	other := ""
	for _, p := range all {
		if p.On(platform) {
			out = append(out, p)
		} else {
			other = p.Platforms[0]
		}
	}
	switch {
	case len(out) > 0:
		return out, nil
	case other != "":
		return nil, &WrongPlatformError{Other: other}
	}
	return nil, ErrPlayerNotFound
}

// On reports whether the player was seen on the platform, or on none that is recorded.
func (p IdentityPlayer) On(platform string) bool {
	if len(p.Platforms) == 0 {
		return true
	}
	for _, x := range p.Platforms {
		if x == platform {
			return true
		}
	}
	return false
}

// LinkPlayed links the member to a player who has played here for MinimumObservedPlaytime. That shows
// the player is real and active, not that the member is that player: so it never takes a player from
// someone else (ErrPlayerClaimed) and never issues a passport.
func (s *Identity) LinkPlayed(ctx context.Context, guildID int64, discordUserID string, playerID int64, platform string) error {
	if s.links == nil || s.links.activity == nil || s.links.serverID == nil {
		return ErrLinkCheckUnavailable
	}
	if err := s.links.requirePlaytime(ctx, guildID, playerID); err != nil {
		return err
	}
	if err := s.store.LinkPlayed(ctx, guildID, discordUserID, playerID, platform); err != nil {
		return err
	}
	slog.Info("component=identity", "event", "linked", "guild_id", guildID, "player_id", playerID, "method", "PLAYTIME")
	s.Deliver(ctx, guildID, discordUserID)
	return nil
}

// --- the check ---------------------------------------------------------------------------------------

// Overview reads where the member stands.
func (s *Identity) Overview(ctx context.Context, guildID int64, discordUserID string) (Overview, error) {
	var o Overview
	var err error
	if o.Link, err = s.store.IdentityLink(ctx, guildID, discordUserID); err != nil {
		return o, err
	}
	if o.Challenge, err = s.store.LatestChallenge(ctx, guildID, discordUserID); err != nil {
		return o, err
	}
	if o.Review, err = s.store.OpenReview(ctx, guildID, discordUserID); err != nil {
		return o, err
	}
	if o.Link == nil {
		o.Passports, err = s.Passports(ctx, guildID, discordUserID)
	}
	return o, err
}

// Start opens an in-game check for a player; an unfinished one of the same member is replaced.
// Limits are counted in the same transaction, so two presses at once cannot pass both.
func (s *Identity) Start(ctx context.Context, guildID int64, discordUserID string, playerID int64, platform string) (*Challenge, error) {
	steps, err := pickSteps(ChallengeSteps)
	if err != nil {
		return nil, err
	}
	now := s.now()
	return s.store.StartChallenge(ctx, Challenge{GuildID: guildID, DiscordUserID: discordUserID, PlayerID: playerID, Platform: platform, Steps: steps, CreatedAt: now, ExpiresAt: now.Add(ChallengeFor)})
}

func (s *Identity) Cancel(ctx context.Context, guildID int64, discordUserID string) error {
	if err := s.store.CancelChallenge(ctx, guildID, discordUserID); err != nil {
		return err
	}
	return s.store.CancelReview(ctx, guildID, discordUserID)
}

// Observe takes a gesture from the log pipeline. It never waits: a full queue drops the gesture and
// the member does it again.
func (s *Identity) Observe(o ObservedEmote) {
	if s == nil {
		return
	}
	select {
	case s.queue <- o:
	default:
		s.mu.Lock()
		s.dropped++
		n := s.dropped
		s.mu.Unlock()
		if n == 1 || n%100 == 0 {
			slog.Warn("component=identity", "event", "gesture_queue_full", "dropped", n)
		}
	}
}

// Run works through the gestures until ctx ends.
func (s *Identity) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case o := <-s.queue:
			s.handle(ctx, o)
		}
	}
}

func (s *Identity) handle(ctx context.Context, o ObservedEmote) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("component=identity", "event", "gesture_panic", "panic", fmt.Sprint(r))
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	s.mu.Lock()
	known := s.seen[o.ServerID]
	s.mu.Unlock()
	if !known {
		if err := s.store.NoteEmoteLog(ctx, o.ServerID); err == nil {
			s.mu.Lock()
			s.seen[o.ServerID] = true
			s.mu.Unlock()
		}
	}
	if !s.Enabled(ctx, o.GuildID) {
		return
	}
	outcomes, err := s.store.ApplyEmote(ctx, o.GuildID, o.ServerID, o.DayZID, o.Emote, o.At)
	if err != nil {
		slog.Warn("component=identity", "event", "gesture_failed", "guild_id", o.GuildID, "err", sanitizeLinkError(err))
	}
	for _, out := range outcomes {
		if out.Linked {
			slog.Info("component=identity", "event", "linked", "guild_id", o.GuildID, "player_id", out.Challenge.PlayerID, "method", MethodInGame)
		}
		s.after(ctx, out)
	}
}

// after does the Discord work of an outcome beside the queue, so one slow call to Discord does not
// hold up the next member's check.
func (s *Identity) after(ctx context.Context, out EmoteOutcome) {
	ctx = context.WithoutCancel(ctx)
	s.finishes <- struct{}{}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("component=identity", "event", "finish_panic", "panic", fmt.Sprint(r))
			}
			<-s.finishes
		}()
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if out.Linked {
			s.Deliver(ctx, out.Challenge.GuildID, out.Challenge.DiscordUserID)
		}
		if s.onChange != nil {
			s.onChange(out)
		}
	}()
}

// --- staff and passports --------------------------------------------------------------------------------

// AskStaff files a request. When the player belongs to someone else it is a recovery.
func (s *Identity) AskStaff(ctx context.Context, guildID, serverID int64, discordUserID string, playerID int64, platform string) (*Review, error) {
	return s.store.CreateReview(ctx, Review{GuildID: guildID, ServerID: serverID, DiscordUserID: discordUserID, PlayerID: playerID, Platform: platform})
}

// Decide answers a request. The caller has already checked that staffID is staff of the community.
func (s *Identity) Decide(ctx context.Context, guildID, reviewID int64, staffID string, approve bool) (*Review, error) {
	r, err := s.store.DecideReview(ctx, guildID, reviewID, staffID, approve)
	if err != nil {
		return nil, err
	}
	slog.Info("component=identity", "event", "review_decided", "guild_id", guildID, "review_id", reviewID, "status", r.Status)
	if approve {
		s.Deliver(ctx, guildID, r.DiscordUserID)
		if r.HolderID != "" {
			s.takeRole(ctx, guildID, r.HolderID)
		}
	}
	return r, nil
}

// Passports lists what the member proved elsewhere and can use here.
func (s *Identity) Passports(ctx context.Context, guildID int64, discordUserID string) ([]Passport, error) {
	list, org, err := s.store.PassportsHere(ctx, guildID, discordUserID)
	if err != nil {
		return nil, err
	}
	for i := range list {
		p := &list[i]
		p.Trusted = p.PlayerID > 0 && s.now().Sub(p.VerifiedAt) < PassportFor && (p.OrganizationID == org || (s.trustOrg != nil && s.trustOrg(p.OrganizationID)))
	}
	return list, nil
}

// UsePassport links the member with an identity they proved elsewhere.
func (s *Identity) UsePassport(ctx context.Context, guildID int64, discordUserID string, passportID int64) error {
	list, err := s.Passports(ctx, guildID, discordUserID)
	if err != nil {
		return err
	}
	for _, p := range list {
		if p.ID == passportID && p.Trusted {
			if err := s.store.UsePassport(ctx, guildID, discordUserID, p); err != nil {
				return err
			}
			s.Deliver(ctx, guildID, discordUserID)
			return nil
		}
	}
	return ErrPassportNotUsable
}

// --- afterwards ------------------------------------------------------------------------------------------

// Deliver gives the role and the nickname of a verified link. Each is recorded and retried on its own;
// neither can undo the link.
func (s *Identity) Deliver(ctx context.Context, guildID int64, discordUserID string) {
	if s.links == nil {
		return
	}
	link, err := s.store.IdentityLink(ctx, guildID, discordUserID)
	if err != nil || link == nil {
		return
	}
	s.links.tellChanged(guildID, discordUserID)
	if s.links.roles != nil && link.RoleSync != RoleSyncAssigned {
		_ = s.links.assignRole(ctx, guildID, discordUserID)
	}
	s.rename(ctx, guildID, discordUserID, link.Gamertag)
}

func (s *Identity) rename(ctx context.Context, guildID int64, discordUserID, gamertag string) {
	if s.links == nil || s.links.nick == nil {
		return
	}
	status := SyncDone
	if err := s.links.nick.SetLinkedNickname(ctx, guildID, discordUserID, gamertag); errors.Is(err, ErrNicknameNotAllowed) {
		status = SyncSkipped // the server's owner and members above Champion keep their name
	} else if err != nil {
		status = SyncFailed
		slog.Warn("component=identity", "event", "nickname_failed", "guild_id", guildID, "err", sanitizeLinkError(err))
	}
	_ = s.store.MarkSync(ctx, guildID, discordUserID, SyncNickname, status)
}

// takeRole removes the Verified role from a member who is no longer linked.
func (s *Identity) takeRole(ctx context.Context, guildID int64, discordUserID string) {
	if s.links == nil {
		return
	}
	s.links.tellChanged(guildID, discordUserID)
	remover, ok := s.links.roles.(RoleRemover)
	if !ok {
		return
	}
	if link, err := s.store.IdentityLink(ctx, guildID, discordUserID); err != nil || link != nil {
		if link != nil {
			_ = s.store.MarkSync(ctx, guildID, discordUserID, SyncRoleRemove, SyncSkipped)
		}
		return // linked again in the meantime: the role is theirs
	}
	status := SyncDone
	if err := remover.RemoveVerifiedRole(ctx, guildID, discordUserID); err != nil && !errors.Is(err, ErrMemberNotInGuild) && !errors.Is(err, ErrRoleNotConfigured) && !errors.Is(err, ErrRoleMissing) {
		status = SyncFailed
		slog.Warn("component=identity", "event", "role_remove_failed", "guild_id", guildID, "err", sanitizeLinkError(err))
	}
	_ = s.store.MarkSync(ctx, guildID, discordUserID, SyncRoleRemove, status)
}

// Resync puts the member's records and Discord in step with their link, whatever the state was.
func (s *Identity) Resync(ctx context.Context, guildID int64, discordUserID string) error {
	if !s.allowLookup("sync:" + discordUserID) {
		return ErrTooManyTries
	}
	if err := s.store.QueueSync(ctx, guildID, discordUserID); err != nil {
		return err
	}
	s.Deliver(ctx, guildID, discordUserID)
	return nil
}

// RetrySync works through unfinished nickname and role removals of a community. The Verified role
// itself is retried by ReconcileRoles, as before.
func (s *Identity) RetrySync(ctx context.Context, guildID int64, limit int) error {
	if !s.Enabled(ctx, guildID) {
		return nil
	}
	jobs, err := s.store.SyncDue(ctx, guildID, identitySyncAttempts, identitySyncEvery, limit)
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if j.Step == SyncRoleRemove {
			s.takeRole(ctx, guildID, j.DiscordUserID)
			continue
		}
		if link, err := s.store.IdentityLink(ctx, guildID, j.DiscordUserID); err == nil && link != nil {
			s.rename(ctx, guildID, j.DiscordUserID, link.Gamertag)
		} else if err == nil {
			_ = s.store.MarkSync(ctx, guildID, j.DiscordUserID, SyncNickname, SyncSkipped)
		}
	}
	return nil
}

// Unlink ends the member's link here. The player, their statistics, points and history stay.
func (s *Identity) Unlink(ctx context.Context, guildID int64, discordUserID, actorID string) (bool, error) {
	done, err := s.store.UnlinkIdentity(ctx, guildID, discordUserID, actorID)
	if err != nil || !done {
		return done, err
	}
	slog.Info("component=identity", "event", "unlinked", "guild_id", guildID, "by_staff", actorID != discordUserID)
	s.takeRole(ctx, guildID, discordUserID)
	return true, nil
}

// Forget ends the member's links in every community that uses the guided link and withdraws their
// passports. Communities that do not use it are left to LinkRepository.UnlinkAllForDiscordUser.
func (s *Identity) Forget(ctx context.Context, discordUserID string) (int64, error) {
	guilds, err := s.store.LinkedGuilds(ctx, discordUserID)
	if err != nil {
		return 0, err
	}
	var n int64
	for _, g := range guilds {
		if !s.Enabled(ctx, g) {
			continue
		}
		done, err := s.Unlink(ctx, g, discordUserID, discordUserID)
		if err != nil {
			return n, err
		}
		if done {
			n++
		}
	}
	return n, s.store.RevokePassports(ctx, discordUserID)
}

func (s *Identity) Events(ctx context.Context, guildID int64, discordUserID string, limit int) ([]IdentityEvent, error) {
	return s.store.IdentityEvents(ctx, guildID, discordUserID, limit)
}

func (s *Identity) Player(ctx context.Context, guildID, playerID int64) (*IdentityPlayer, error) {
	return s.store.IdentityPlayer(ctx, guildID, playerID)
}
