package linking

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
)

// ErrPlayerNotFound means Champion has not observed the requested PlayStation name.
var ErrPlayerNotFound = errors.New("player not found")
var ErrAlreadyLinked = errors.New("account already linked")
var ErrPlayerClaimed = errors.New("player already linked")
var ErrPlaytimeRequired = errors.New("minimum observed playtime required")

// ErrAmbiguousPlayer means the name matches more than one pending request, so none is chosen:
// the caller must name the member and the player (PendingLinksByPlayerName, ApprovePending).
// UnlinkPlayer returns it when more than one player of that name is linked.
var ErrAmbiguousPlayer = errors.New("more than one pending request matches that name")

// ErrPlayerNotLinked means the player is known but no Discord account is linked to it.
var ErrPlayerNotLinked = errors.New("player not linked")
var ErrLinkCheckUnavailable = errors.New("link check unavailable")

// ErrNoConnectedServer means the guild has no active DayZ server: a
// configuration state for an admin to fix, not a backend outage.
var ErrNoConnectedServer = errors.New("no connected server")

// ErrMultipleConnectedServers is returned by server resolvers that need one
// server (admin diagnostics) when several are active and none is selected.
// Linking itself never needs a single server (see Request).
var ErrMultipleConnectedServers = errors.New("multiple connected servers")

// The outcomes below refine the two broad ones above so the player (and an
// admin reading the logs) can tell exactly why a /link did not go through.
// Each wraps its broad parent, so errors.Is(err, ErrLinkCheckUnavailable) /
// errors.Is(err, ErrPlaytimeRequired) keep matching for existing callers.

// ErrInvalidUsername means the typed name cannot be a console username
// (a Discord mention, a URL, far too short/long) - rejected before any lookup.
var ErrInvalidUsername = errors.New("invalid username")

// ErrInstallationNotConfigured means the guild has no active game server to
// verify against (no /server connect or SaaS installation yet). It wraps
// ErrNoConnectedServer - deliberately NOT ErrLinkCheckUnavailable, which is
// reserved for real backend failures.
var ErrInstallationNotConfigured = fmt.Errorf("%w: installation not configured", ErrNoConnectedServer)

// ErrActivityUnavailable means the activity store could not be read (database
// failure), which is distinct from the player simply having no activity.
var ErrActivityUnavailable = fmt.Errorf("%w: activity data unavailable", ErrLinkCheckUnavailable)

// ErrPlayerNotObserved means the name is known to Champion but no connected
// time has been recorded for it on any of the guild's active servers.
var ErrPlayerNotObserved = fmt.Errorf("%w: player not observed on any connected server", ErrPlaytimeRequired)

// MinimumObservedPlaytime is how long a player must have been observed
// connected to ONE server before a link request is accepted. Time on
// different servers is never added together.
const MinimumObservedPlaytime = 5 * time.Minute

// PlaytimeShortfallError reports some, but not enough, observed playtime.
type PlaytimeShortfallError struct {
	Observed, Required time.Duration
}

func (e *PlaytimeShortfallError) Error() string {
	return fmt.Sprintf("observed %s of required %s", e.Observed.Truncate(time.Second), e.Required)
}

func (e *PlaytimeShortfallError) Unwrap() error { return ErrPlaytimeRequired }

// PlayerCandidate is a known player returned by the repository.
type PlayerCandidate struct {
	ID          int64
	DayZID      string
	DisplayName string
}

// LinkRecord is a pending or verified Discord-to-DayZ association.
type LinkRecord struct {
	GuildID       int64
	DiscordUserID string
	PlayerID      int64
	RequestedName string
	Status        string
	ChallengeHash string
	ExpiresAt     time.Time
}

const (
	StatusPending  = "PENDING"
	StatusVerified = "VERIFIED"
	StatusRejected = "REJECTED"
	StatusUnlinked = "UNLINKED"
	StatusExpired  = "EXPIRED"
)

// Repository is the linking persistence boundary. SQL stays out of Discord handlers.
type Repository interface {
	FindPlayers(ctx context.Context, guildID int64, name string) ([]PlayerCandidate, error)
	GetByDiscord(ctx context.Context, guildID int64, discordUserID string) (*LinkRecord, error)
	GetByPlayer(ctx context.Context, guildID, playerID int64) (*LinkRecord, error)
	CreatePending(ctx context.Context, link LinkRecord) error
	Unlink(ctx context.Context, guildID int64, discordUserID string) error
	// Verify promotes a guild's pending link for discordUserID to VERIFIED, only while it still
	// points at playerID.
	Verify(ctx context.Context, guildID int64, discordUserID string, playerID int64) error
}

// ChallengeRepository backs the disconnect-then-reconnect ADM verification
// challenge and the admin manual-approval fallback. Optional: a Repository
// that doesn't also implement this can still create pending links, but they
// can never complete.
type ChallengeRepository interface {
	// RecordChallengeDisconnect marks the first observed disconnect for a
	// pending link's player after the challenge was issued. Returns false if
	// there was no matching, not-yet-disconnected pending challenge.
	RecordChallengeDisconnect(ctx context.Context, guildID, playerID int64, at time.Time) (bool, error)
	// CompletePendingChallenge completes a pending link whose player
	// disconnected (per RecordChallengeDisconnect) and has now reconnected.
	// Returns the Discord user ID and ok=true on success.
	CompletePendingChallenge(ctx context.Context, guildID, playerID int64, at time.Time) (discordUserID string, ok bool, err error)
	// GetPendingLinkByPlayerName resolves a pending link by DayZ display name,
	// for the admin manual-approval fallback.
	GetPendingLinkByPlayerName(ctx context.Context, guildID int64, name string) (discordUserID string, playerID int64, ok bool, err error)
}

// Verified-role sync states (player_links.role_sync_status, migration 0056).
// A VERIFIED link and an assigned Discord role are separate facts: the link is
// the source of truth for ownership; the role is delivered, and re-delivered,
// on top of it.
const (
	RoleSyncPending    = "PENDING"     // verified, role not yet confirmed by Discord
	RoleSyncAssigned   = "ASSIGNED"    // Discord confirmed the role
	RoleSyncFailed     = "FAILED"      // last attempt failed; retried by ReconcileRoles
	RoleSyncMemberGone = "MEMBER_GONE" // the member left the guild; nothing to assign
)

// ErrRoleNotConfigured means no Verified role is configured; pending links
// wait (unchanged) until one is.
var ErrRoleNotConfigured = errors.New("verified role not configured")

// ErrMemberNotInGuild means the Discord member is no longer in the guild.
var ErrMemberNotInGuild = errors.New("discord member not in guild")

// RoleSyncRepository persists Verified-role delivery. Optional: without it
// role assignment is attempted once, as before, with no retry.
type RoleSyncRepository interface {
	MarkRoleSynced(ctx context.Context, guildID int64, discordUserID, status, errMsg string) error
	ListRoleSyncDue(ctx context.Context, guildID int64, maxAttempts int, retryAfter time.Duration, limit int) ([]string, error)
}

// Role reconciliation bounds: a link is retried at most roleSyncMaxAttempts
// times, no more often than roleSyncRetryAfter.
const (
	roleSyncMaxAttempts = 10
	roleSyncRetryAfter  = 5 * time.Minute
)

// RoleAssigner assigns the configured @Verified role after a link completes.
// This app serves a single Discord guild per process (mirroring
// KillfeedPublisher's binding), so no guild ID is needed per call.
// Nicknamer sets a linked member's Discord nickname to their gamertag. Optional: unset means
// nicknames are left alone.
type Nicknamer interface {
	SetLinkedNickname(ctx context.Context, guildID int64, discordUserID, gamertag string) error
}

type RoleAssigner interface {
	// AssignVerifiedRole gives discordUserID the Verified role of the Discord server whose guild
	// row is guildID: each customer guild has its own role.
	AssignVerifiedRole(ctx context.Context, guildID int64, discordUserID string) error
}

// Notifier tells the player their link finished verifying. Completion can
// happen with no active Discord interaction to reply to (the ADM
// disconnect/reconnect challenge completes from background log processing),
// so this is a DM, not an interaction response.
type Notifier interface {
	NotifyVerified(ctx context.Context, discordUserID string, roleAssigned bool) error
}

// LinkVerificationService creates pending links. It intentionally does not
// auto-verify a typed username: current ADM data cannot prove Discord ownership.
// Verification instead comes from ChallengeRepository (an observed ADM
// disconnect-then-reconnect, or an admin's manual approval).
type LinkVerificationService struct {
	repo      Repository
	activity  ActivityReader
	serverID  ServerResolver
	challenge ChallengeRepository
	roles     RoleAssigner
	notifier  Notifier
	roleSync  RoleSyncRepository
	nick      Nicknamer
	// roleHealth is the per-guild Verified-role status (role_health.go).
	roleHealth roleHealthBook
	// identity is the guided link (identity.go). In a community that uses it, a name alone never
	// links and unlinking goes through it.
	identity *Identity
	// changed is told whose link was completed or ended (SetLinkObserver).
	changed atomic.Pointer[func(guildID int64, discordUserID string)]
}

// SetLinkObserver sets what is told, after it is stored, that a member's link was completed or ended.
// It must return at once.
func (s *LinkVerificationService) SetLinkObserver(f func(guildID int64, discordUserID string)) {
	if s != nil {
		s.changed.Store(&f)
	}
}

func (s *LinkVerificationService) tellChanged(guildID int64, discordUserID string) {
	if s == nil {
		return
	}
	if f := s.changed.Load(); f != nil {
		(*f)(guildID, discordUserID)
	}
}

type ActivityReader interface {
	GetObservedPlaytime(context.Context, int64, int64, int64, time.Time) (time.Duration, error)
}

// ServerResolver lists a guild's active servers: exactly the servers whose ADM
// activity is being ingested (the same predicate that starts the workers).
type ServerResolver interface {
	ActiveServerIDs(context.Context, int64) ([]int64, error)
}

// SetRoleAssigner attaches the role assigner after construction, for callers
// (like app.go) where the Discord client isn't ready yet when the service is
// first built. Optional: unset means role assignment is skipped.
func (s *LinkVerificationService) SetRoleAssigner(r RoleAssigner) {
	if s == nil {
		return
	}
	s.roles = r
}

// SetNicknamer attaches the nickname setter: a verified link renames the member to their
// gamertag.
func (s *LinkVerificationService) SetNicknamer(n Nicknamer) {
	if s == nil {
		return
	}
	s.nick = n
}

// SetNotifier attaches the notifier after construction, for the same
// late-binding reason as SetRoleAssigner. Optional: unset means the player
// is not messaged when their link completes.
func (s *LinkVerificationService) SetNotifier(n Notifier) {
	if s == nil {
		return
	}
	s.notifier = n
}

func NewService(repo Repository, extras ...any) *LinkVerificationService {
	s := &LinkVerificationService{repo: repo}
	for _, extra := range extras {
		if v, ok := extra.(ActivityReader); ok {
			s.activity = v
		}
		if v, ok := extra.(ServerResolver); ok {
			s.serverID = v
		}
		if v, ok := extra.(ChallengeRepository); ok {
			s.challenge = v
		}
		if v, ok := extra.(RoleAssigner); ok {
			s.roles = v
		}
		if v, ok := extra.(Notifier); ok {
			s.notifier = v
		}
		if v, ok := extra.(RoleSyncRepository); ok {
			s.roleSync = v
		}
	}
	return s
}

// Request creates a PENDING link after exact case-insensitive player resolution.
func (s *LinkVerificationService) Request(ctx context.Context, guildID int64, discordUserID, username string) (*LinkRecord, error) {
	if s == nil || s.repo == nil || s.activity == nil || s.serverID == nil {
		slog.Warn("component=link", "guild", guildID, "server_resolved", false, "database_available", s != nil && s.repo != nil, "activity_query", "not_run", "error_class", "SERVER_CONTEXT_UNAVAILABLE")
		return nil, ErrLinkCheckUnavailable
	}
	if s.identity.Enabled(ctx, guildID) {
		return nil, ErrGuidedLink
	}
	username = strings.TrimSpace(username)
	if username == "" {
		return nil, ErrPlayerNotFound
	}
	if !plausibleUsername(username) {
		return nil, ErrInvalidUsername
	}
	if existing, err := s.repo.GetByDiscord(ctx, guildID, discordUserID); err != nil {
		slog.Warn("component=link", "guild", guildID, "server_resolved", false, "database_available", false, "activity_query", "not_run", "error_class", "DATABASE_UNAVAILABLE")
		return nil, ErrLinkCheckUnavailable
	} else if existing != nil && existing.Status == StatusVerified {
		return existing, ErrAlreadyLinked
	}

	candidates, err := s.repo.FindPlayers(ctx, guildID, username)
	if err != nil {
		slog.Warn("component=link", "guild", guildID, "server_resolved", false, "database_available", false, "activity_query", "not_run", "error_class", "PLAYER_LOOKUP_FAILED")
		return nil, ErrLinkCheckUnavailable
	}
	if len(candidates) != 1 {
		return nil, ErrPlayerNotFound
	}
	candidate := candidates[0]
	if err := s.requirePlaytime(ctx, guildID, candidate.ID); err != nil {
		return nil, err
	}
	if claimed, err := s.repo.GetByPlayer(ctx, guildID, candidate.ID); err != nil {
		return nil, ErrLinkCheckUnavailable
	} else if claimed != nil && claimed.Status == StatusVerified {
		return nil, ErrPlayerClaimed
	}

	// The playtime check is the verification: the link is verified at once, with no
	// disconnect/reconnect challenge. The challenge row is written already expired so a later
	// reconnect can never complete it a second time.
	challenge := make([]byte, 24)
	if _, err := rand.Read(challenge); err != nil {
		return nil, err
	}
	link := LinkRecord{
		GuildID:       guildID,
		DiscordUserID: discordUserID,
		PlayerID:      candidate.ID,
		RequestedName: candidate.DisplayName,
		Status:        StatusPending,
		ChallengeHash: hex.EncodeToString(challenge),
		ExpiresAt:     time.Now(),
	}
	if err := s.repo.CreatePending(ctx, link); err != nil {
		return nil, err
	}
	if err := s.complete(ctx, guildID, discordUserID, candidate.ID); err != nil {
		return nil, err
	}
	link.Status = StatusVerified
	return &link, nil
}

// requirePlaytime reports whether the player was seen on one of the community's servers for
// MinimumObservedPlaytime.
func (s *LinkVerificationService) requirePlaytime(ctx context.Context, guildID, playerID int64) error {
	serverIDs, serverErr := s.serverID.ActiveServerIDs(ctx, guildID)
	if serverErr != nil {
		slog.Warn("component=link", "guild", guildID, "server_resolved", false, "database_available", false, "activity_query", "not_run", "error_class", "SERVER_LOOKUP_FAILED", "message", sanitizeLinkError(serverErr))
		return ErrLinkCheckUnavailable
	}
	if len(serverIDs) == 0 {
		slog.Warn("component=link", "guild", guildID, "server_resolved", false, "database_available", true, "activity_query", "not_run", "error_class", "NO_CONNECTED_SERVER")
		return ErrInstallationNotConfigured
	}
	// Each active server is judged on its own and the best SINGLE server
	// counts. Playtime is never summed across servers: 3 minutes on one
	// server and 3 on another is not 5 minutes observed anywhere.
	var playtime time.Duration
	var bestServer int64
	now := time.Now()
	for _, serverID := range serverIDs {
		observed, activityErr := s.activity.GetObservedPlaytime(ctx, guildID, serverID, playerID, now)
		if activityErr != nil {
			var sqlState string
			var stater sqlStater
			if errors.As(activityErr, &stater) {
				sqlState = stater.SQLState()
			}
			slog.Warn("component=link", "stage", "activity_lookup", "guild", guildID, "server_id", serverID, "server_resolved", true, "database_available", false, "activity_query", "failure", "error_class", "ACTIVITY_LOOKUP_FAILED", "sql_state", sqlState, "message", sanitizeLinkError(activityErr))
			return ErrActivityUnavailable
		}
		if observed > playtime {
			playtime, bestServer = observed, serverID
		}
	}
	slog.Info("component=link", "guild", guildID, "servers", len(serverIDs), "best_server_id", bestServer, "server_resolved", true, "activity_query", "success", "observed_seconds", int64(playtime/time.Second))
	if playtime <= 0 {
		return ErrPlayerNotObserved
	}
	if playtime < MinimumObservedPlaytime {
		return &PlaytimeShortfallError{Observed: playtime, Required: MinimumObservedPlaytime}
	}
	return nil
}

func (s *LinkVerificationService) Unlink(ctx context.Context, guildID int64, discordUserID string) error {
	return s.unlinkBy(ctx, guildID, discordUserID, discordUserID)
}

func (s *LinkVerificationService) unlinkBy(ctx context.Context, guildID int64, discordUserID, actorID string) error {
	if s.identity.Enabled(ctx, guildID) {
		_, err := s.identity.Unlink(ctx, guildID, discordUserID, actorID)
		return err
	}
	if err := s.repo.Unlink(ctx, guildID, discordUserID); err != nil {
		return err
	}
	s.tellChanged(guildID, discordUserID)
	return nil
}

// Status returns the current link for a Discord user without exposing internal IDs.
func (s *LinkVerificationService) Status(ctx context.Context, guildID int64, discordUserID string) (*LinkRecord, error) {
	return s.repo.GetByDiscord(ctx, guildID, discordUserID)
}

// ObserveDisconnect records the first leg of the disconnect-then-reconnect
// verification challenge for playerID's pending link, if one exists. A no-op
// (not an error) when there is no matching pending challenge - most
// disconnects have nothing to do with linking.
func (s *LinkVerificationService) ObserveDisconnect(ctx context.Context, guildID, playerID int64, at time.Time) error {
	if s == nil || s.challenge == nil {
		return nil
	}
	_, err := s.challenge.RecordChallengeDisconnect(ctx, guildID, playerID, at)
	return err
}

// ObserveConnect completes playerID's pending link if it already has an
// observed disconnect (per ObserveDisconnect) - proving the same account
// just disconnected and reconnected, which is the whole challenge. A no-op
// when there is no completable challenge.
func (s *LinkVerificationService) ObserveConnect(ctx context.Context, guildID, playerID int64, at time.Time) error {
	if s == nil || s.challenge == nil {
		return nil
	}
	discordUserID, ok, err := s.challenge.CompletePendingChallenge(ctx, guildID, playerID, at)
	if err != nil || !ok {
		return err
	}
	return s.complete(ctx, guildID, discordUserID, playerID)
}

// UnlinkPlayer removes whichever Discord account is linked to the named player: staff undoing a
// wrong claim (links are verified on request, so anyone with the gamertag's 5 minutes can claim
// it first). It returns the Discord user that was unlinked.
func (s *LinkVerificationService) UnlinkPlayer(ctx context.Context, guildID int64, playerName string) (string, error) {
	if s == nil || s.repo == nil {
		return "", ErrLinkCheckUnavailable
	}
	candidates, err := s.repo.FindPlayers(ctx, guildID, strings.TrimSpace(playerName))
	if err != nil {
		return "", ErrLinkCheckUnavailable
	}
	if len(candidates) == 0 {
		return "", ErrPlayerNotFound
	}
	// Several players can carry one name. The name then stands for a link only when exactly one
	// of them has one; with two, none is chosen and nothing is removed.
	var link *LinkRecord
	for _, candidate := range candidates {
		found, err := s.repo.GetByPlayer(ctx, guildID, candidate.ID)
		if err != nil {
			return "", ErrLinkCheckUnavailable
		}
		if found == nil || (found.Status != StatusVerified && found.Status != StatusPending) {
			continue
		}
		if link != nil {
			return "", ErrAmbiguousPlayer
		}
		link = found
	}
	if link == nil {
		return "", ErrPlayerNotLinked
	}
	if err := s.unlinkBy(ctx, guildID, link.DiscordUserID, "staff"); err != nil {
		return "", err
	}
	return link.DiscordUserID, nil
}

// ApproveManually completes a pending link for the named player without
// requiring the disconnect/reconnect challenge - the admin fallback for when
// a player can't reconnect in time or the ADM pipeline is degraded. It returns the Discord user
// whose link was verified, so the admin sees who they approved.
func (s *LinkVerificationService) ApproveManually(ctx context.Context, guildID int64, playerName string) (string, error) {
	if s == nil {
		return "", ErrLinkCheckUnavailable
	}
	if s.challenge == nil {
		return "", ErrLinkCheckUnavailable
	}
	// More than one pending request can carry the name (two player rows with the same display
	// name, each asked for by a different member). Approving one of them unasked would verify a
	// member for a player the admin may not mean, so none is.
	if lister, ok := s.challenge.(pendingLinkLister); ok {
		pending, err := lister.ListPendingLinksByPlayerName(ctx, guildID, strings.TrimSpace(playerName))
		if err != nil {
			return "", ErrLinkCheckUnavailable
		}
		switch len(pending) {
		case 0:
			return "", ErrPlayerNotFound
		case 1:
			return pending[0].DiscordUserID, s.complete(ctx, guildID, pending[0].DiscordUserID, pending[0].PlayerID)
		}
		return "", ErrAmbiguousPlayer
	}
	discordUserID, playerID, ok, err := s.challenge.GetPendingLinkByPlayerName(ctx, guildID, strings.TrimSpace(playerName))
	if err != nil {
		return "", ErrLinkCheckUnavailable
	}
	if !ok {
		return "", ErrPlayerNotFound
	}
	return discordUserID, s.complete(ctx, guildID, discordUserID, playerID)
}

// PendingLink is one pending link request: the member who asked and the player they asked for.
type PendingLink struct {
	DiscordUserID string
	PlayerID      int64
	PlayerName    string
	LastSeenAt    *time.Time
}

// pendingLinkLister is the optional part of a ChallengeRepository that lists every pending
// request for a display name. A name is not unique in a guild, so there can be more than one.
type pendingLinkLister interface {
	ListPendingLinksByPlayerName(ctx context.Context, guildID int64, name string) ([]PendingLink, error)
}

// PendingLinksByPlayerName lists the guild's pending link requests whose player carries the
// name. With a repository that cannot list, it is the single request the repository resolves.
func (s *LinkVerificationService) PendingLinksByPlayerName(ctx context.Context, guildID int64, playerName string) ([]PendingLink, error) {
	if s == nil || s.challenge == nil {
		return nil, ErrLinkCheckUnavailable
	}
	name := strings.TrimSpace(playerName)
	if lister, ok := s.challenge.(pendingLinkLister); ok {
		out, err := lister.ListPendingLinksByPlayerName(ctx, guildID, name)
		if err != nil {
			return nil, ErrLinkCheckUnavailable
		}
		return out, nil
	}
	discordUserID, playerID, ok, err := s.challenge.GetPendingLinkByPlayerName(ctx, guildID, name)
	if err != nil {
		return nil, ErrLinkCheckUnavailable
	}
	if !ok {
		return nil, nil
	}
	return []PendingLink{{DiscordUserID: discordUserID, PlayerID: playerID, PlayerName: name}}, nil
}

// ApprovePending completes one named pending request: the admin fallback of ApproveManually for
// an exact member and player. It checks again that the member's link is still pending and still
// points at that player, so a request that was cancelled, completed or replaced since it was
// listed is refused (ErrPlayerNotFound) and nothing is verified.
func (s *LinkVerificationService) ApprovePending(ctx context.Context, guildID int64, discordUserID string, playerID int64) error {
	if s == nil || s.repo == nil || s.challenge == nil {
		return ErrLinkCheckUnavailable
	}
	link, err := s.repo.GetByDiscord(ctx, guildID, discordUserID)
	if err != nil {
		return ErrLinkCheckUnavailable
	}
	if link == nil || link.Status != StatusPending || link.PlayerID != playerID {
		return ErrPlayerNotFound
	}
	return s.complete(ctx, guildID, discordUserID, playerID)
}

// complete promotes the link to VERIFIED, assigns the configured role, and
// DMs the player. Role assignment and notification failures (or either being
// unconfigured) are logged, not fatal - the link itself is the source of
// truth; the role and message are conveniences on top of it.
// Calling Verify here is redundant-but-harmless when reached via
// ObserveConnect (CompletePendingChallenge already flipped player_links in
// its own transaction) and required when reached via ApproveManually (which
// never touches player_links itself).
func (s *LinkVerificationService) complete(ctx context.Context, guildID int64, discordUserID string, playerID int64) error {
	if err := s.repo.Verify(ctx, guildID, discordUserID, playerID); err != nil {
		return err
	}
	s.tellChanged(guildID, discordUserID)
	roleAssigned := false
	if s.roles != nil {
		roleAssigned = s.assignRole(ctx, guildID, discordUserID) == nil
	}
	if s.nick != nil {
		if link, err := s.repo.GetByDiscord(ctx, guildID, discordUserID); err == nil && link != nil && strings.TrimSpace(link.RequestedName) != "" {
			if err := s.nick.SetLinkedNickname(ctx, guildID, discordUserID, link.RequestedName); err != nil {
				slog.Warn("component=link", "msg", "nickname not changed", "err", err.Error())
			}
		}
	}
	if s.notifier != nil {
		if err := s.notifier.NotifyVerified(ctx, discordUserID, roleAssigned); err != nil {
			slog.Warn("component=link", "msg", "verification notification failed", "err", err.Error())
		}
	}
	return nil
}

// plausibleUsername rejects input that cannot be a console username before it
// reaches the player lookup: Discord mentions, URLs, control characters, and
// lengths no console platform allows. It is deliberately lenient beyond that
// (Xbox gamertags may contain spaces and a "#1234" suffix); an unknown but
// plausible name is reported as ErrPlayerNotFound instead.
func plausibleUsername(name string) bool {
	n := len([]rune(name))
	if n < 3 || n > 32 {
		return false
	}
	if strings.ContainsAny(name, "@<>/\\:") {
		return false
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// assignRole delivers the Verified role and records the outcome. A link that
// is VERIFIED but whose role failed stays FAILED (retried by ReconcileRoles),
// never mistaken for assigned.
func (s *LinkVerificationService) assignRole(ctx context.Context, guildID int64, discordUserID string) error {
	err := s.roles.AssignVerifiedRole(ctx, guildID, discordUserID)
	status := RoleSyncAssigned
	switch {
	case err == nil:
	case errors.Is(err, ErrRoleNotConfigured), errors.Is(err, ErrRoleMissing), errors.Is(err, ErrRoleNotAssignable):
		// A reason that is the whole server's, not this link's: no role is configured (a
		// choice), or the configured one is gone or not assignable (a fault with one owner
		// action). Said once per server and change of status, not once per link; the link is
		// left as it is, none of its attempts spent, for when the configuration is right.
		s.roleHealth.note(guildID, roleHealthOf(err), roleReasonOf(err))
		return err
	case errors.Is(err, ErrMemberNotInGuild):
		status = RoleSyncMemberGone
	default:
		status = RoleSyncFailed
	}
	if err != nil {
		slog.Warn("component=link", "msg", "verified role assignment failed", "guild", guildID, "role_sync_status", status, "err", sanitizeLinkError(err))
	} else {
		s.roleHealth.note(guildID, RoleHealthOK, "")
	}
	if s.roleSync != nil {
		if markErr := s.roleSync.MarkRoleSynced(ctx, guildID, discordUserID, status, sanitizeLinkError(err)); markErr != nil {
			slog.Warn("component=link", "msg", "role sync state not recorded", "err", sanitizeLinkError(markErr))
		}
	}
	return err
}

// ReconcileRoles re-delivers the Verified role to VERIFIED links whose role
// assignment is still PENDING or FAILED - including ones that failed before a
// process restart. Idempotent (Discord's role add is idempotent, and ASSIGNED
// links are never selected); bounded per call by limit, and per link by
// roleSyncMaxAttempts/roleSyncRetryAfter. It never touches a link that is not
// VERIFIED, so the verification challenge is unaffected. Returns how many
// roles were assigned.
func (s *LinkVerificationService) ReconcileRoles(ctx context.Context, guildID int64, limit int) (int, error) {
	if s == nil || s.roles == nil || s.roleSync == nil {
		return 0, nil
	}
	if cfg, ok := s.roles.(RoleConfigReader); ok {
		role, cfgErr := cfg.ConfiguredVerifiedRole(ctx, guildID)
		switch {
		case cfgErr != nil:
			// Unknown is not "unconfigured": fall through and let the attempt speak.
		case role == "":
			s.roleHealth.note(guildID, RoleHealthNotConfigured, "")
			return 0, nil // a choice: nothing to deliver, nothing to ask Discord, nothing to repeat
		default:
			s.roleHealth.configChanged(guildID, role)
		}
	}
	if s.roleHealth.waiting(guildID) {
		return 0, nil // a standing server-wide fault: tried again at its own, slower pace
	}
	if s.roleHealth.probing(guildID) {
		limit = 1 // the probe of a faulted server is one member, not a batch
	}
	due, err := s.roleSync.ListRoleSyncDue(ctx, guildID, roleSyncMaxAttempts, roleSyncRetryAfter, limit)
	if err != nil {
		return 0, err
	}
	assigned := 0
	for _, discordUserID := range due {
		if ctx.Err() != nil {
			return assigned, ctx.Err()
		}
		err := s.assignRole(ctx, guildID, discordUserID)
		switch {
		case err == nil:
			assigned++
		case errors.Is(err, ErrRoleNotConfigured), errors.Is(err, ErrRoleMissing), errors.Is(err, ErrRoleNotAssignable):
			return assigned, nil // a server-wide reason: nothing else in this batch can succeed
		}
	}
	if len(due) > 0 {
		slog.Info("component=link", "event", "role_reconcile", "guild", guildID, "due", len(due), "assigned", assigned)
	}
	return assigned, nil
}

// sqlStater matches *pgconn.PgError without importing pgx into this package.
type sqlStater interface{ SQLState() string }

// sanitizeLinkError returns a bounded, credential-free error message safe to
// log. Query-execution errors do not normally carry secrets, but connection
// setup errors can echo a DSN, so anything resembling one is redacted.
func sanitizeLinkError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	for _, marker := range []string{"password", "://", "@", "token", "secret"} {
		if strings.Contains(lower, marker) {
			return "redacted"
		}
	}
	const maxLen = 200
	if len(msg) > maxLen {
		msg = msg[:maxLen]
	}
	return msg
}
