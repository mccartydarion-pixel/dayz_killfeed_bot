//go:build integration

package repository

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/linking"
)

// identityWorld is one community with players, driven through the real service and database.
type identityWorld struct {
	saasFixture
	t     *testing.T
	repo  *IdentityRepository
	svc   *linking.Identity
	links *linking.LinkVerificationService
	disc  *fakeDiscord
	n     int64
}

type fakeDiscord struct {
	mu              sync.Mutex
	roles           map[string]bool
	nick            map[string]string
	failRole, fails atomic.Bool
}

func (f *fakeDiscord) AssignVerifiedRole(_ context.Context, _ int64, u string) error {
	if f.failRole.Load() {
		return errors.New("discord is down")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.roles[u] = true
	return nil
}
func (f *fakeDiscord) RemoveVerifiedRole(_ context.Context, _ int64, u string) error {
	if f.fails.Load() {
		return errors.New("discord is down")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.roles, u)
	return nil
}
func (f *fakeDiscord) SetLinkedNickname(_ context.Context, _ int64, u, name string) error {
	if f.fails.Load() {
		return errors.New("discord is down")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nick[u] = name
	return nil
}
func (f *fakeDiscord) has(u string) bool { f.mu.Lock(); defer f.mu.Unlock(); return f.roles[u] }

var identitySeq atomic.Int64

func newIdentityWorld(t *testing.T, trusted func(int64) bool) *identityWorld {
	t.Helper()
	db := saasIntegrationDB(t)
	w := &identityWorld{saasFixture: newSaaSFixture(t, db), t: t, repo: NewIdentityRepository(db.Pool), n: time.Now().UnixNano(), disc: &fakeDiscord{roles: map[string]bool{}, nick: map[string]string{}}}
	links := NewLinkRepository(db.Pool)
	w.links = linking.NewService(links, NewActivityRepository(db.Pool), NewServerRepository(db.Pool), links)
	w.links.SetRoleAssigner(w.disc)
	w.links.SetNicknamer(w.disc)
	w.svc = linking.NewIdentity(w.repo, w.links, func(context.Context, int64) bool { return true }, trusted)
	return w
}

func (w *identityWorld) ctx() context.Context { return context.Background() }
func (w *identityWorld) user() string         { return fmt.Sprintf("idu-%d-%d", w.n, identitySeq.Add(1)) }

func (w *identityWorld) player(dayzID, name string) int64 {
	w.t.Helper()
	id, err := NewPlayerRepository(w.repo.pool).UpsertPlayer(w.ctx(), w.GuildRowID, dayzID, name, time.Now())
	if err != nil {
		w.t.Fatal(err)
	}
	if err := NewActivityRepository(w.repo.pool).Connect(w.ctx(), w.GuildRowID, w.ServerRowID, id, time.Now()); err != nil {
		w.t.Fatal(err)
	}
	return id
}

func (w *identityWorld) newPlayer() (int64, string) {
	d := fmt.Sprintf("dz-%d-%d", w.n, identitySeq.Add(1))
	return w.player(d, "P"+d[len(d)-9:]), d
}

func (w *identityWorld) start(user string, player int64) *linking.Challenge {
	w.t.Helper()
	c, err := w.svc.Start(w.ctx(), w.GuildRowID, user, player, linking.PlatformPlayStation)
	if err != nil {
		w.t.Fatalf("start: %v", err)
	}
	return c
}

func (w *identityWorld) emote(dayz, name string, at time.Time) []linking.EmoteOutcome {
	w.t.Helper()
	out, err := w.repo.ApplyEmote(w.ctx(), w.GuildRowID, w.ServerRowID, dayz, name, at)
	if err != nil {
		w.t.Fatal(err)
	}
	return out
}

// pass does the whole check as the player would.
func (w *identityWorld) pass(c *linking.Challenge, dayz string) linking.EmoteOutcome {
	w.t.Helper()
	var last []linking.EmoteOutcome
	for i, s := range c.Steps {
		last = w.emote(dayz, s, c.CreatedAt.Add(time.Duration(i+1)*time.Second))
	}
	for _, o := range last {
		if o.Challenge.ID == c.ID {
			return o
		}
	}
	w.t.Fatal("the check had no outcome")
	return linking.EmoteOutcome{}
}

func (w *identityWorld) prove(user string, player int64, dayz string) linking.EmoteOutcome {
	return w.pass(w.start(user, player), dayz)
}

func (w *identityWorld) linked(user string) int64 {
	w.t.Helper()
	l, err := w.repo.IdentityLink(w.ctx(), w.GuildRowID, user)
	if err != nil {
		w.t.Fatal(err)
	}
	if l == nil {
		return 0
	}
	return l.PlayerID
}

func (w *identityWorld) one(q string, args ...any) (n int64) {
	w.t.Helper()
	if err := w.repo.pool.QueryRow(w.ctx(), q, args...).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

func (w *identityWorld) exec(q string, args ...any) {
	w.t.Helper()
	if _, err := w.repo.pool.Exec(w.ctx(), q, args...); err != nil {
		w.t.Fatal(err)
	}
}

func TestIdentityNameAloneNeverLinks(t *testing.T) {
	w := newIdentityWorld(t, nil)
	player, _ := w.newPlayer()
	p, _ := w.svc.Player(w.ctx(), w.GuildRowID, player)
	thief := w.user()
	if _, err := w.links.Request(w.ctx(), w.GuildRowID, thief, p.Gamertag); !errors.Is(err, linking.ErrGuidedLink) {
		t.Fatalf("the old way still links: %v", err)
	}
	found, err := w.svc.Find(w.ctx(), w.GuildRowID, thief, linking.PlatformPlayStation, p.Gamertag)
	if err != nil || len(found) != 1 || found[0].PlayerID != player {
		t.Fatalf("%+v %v", found, err)
	}
	c := w.start(thief, player)
	if w.linked(thief) != 0 {
		t.Fatal("finding the player linked it")
	}
	// Somebody else making the gestures proves nothing about this player.
	_, other := w.newPlayer()
	for i, s := range c.Steps {
		w.emote(other, s, c.CreatedAt.Add(time.Duration(i+1)*time.Second))
	}
	if w.linked(thief) != 0 {
		t.Fatal("another player's gestures passed the check")
	}
}

func TestIdentityCheckLinksAndKeepsEverything(t *testing.T) {
	w := newIdentityWorld(t, nil)
	player, dayz := w.newPlayer()
	user := w.user()
	w.exec(`INSERT INTO player_points(guild_id,player_id,balance) VALUES($1,$2,777)`, w.GuildRowID, player)
	if o := w.prove(user, player, dayz); !o.Linked || o.Review != nil {
		t.Fatalf("%+v", o)
	}
	l, _ := w.repo.IdentityLink(w.ctx(), w.GuildRowID, user)
	if l == nil || l.PlayerID != player || l.Method != linking.MethodInGame || l.Platform != linking.PlatformPlayStation {
		t.Fatalf("%+v", l)
	}
	w.svc.Deliver(w.ctx(), w.GuildRowID, user)
	if !w.disc.has(user) || w.disc.nick[user] == "" {
		t.Fatal("role or nickname missing")
	}
	// The rest of Champion reads player_links; it sees the same link.
	if id, err := NewLinkRepository(w.repo.pool).GetVerifiedPlayerByDiscord(w.ctx(), w.GuildRowID, user); err != nil || id != player {
		t.Fatal(id, err)
	}
	if done, err := w.svc.Unlink(w.ctx(), w.GuildRowID, user, user); !done || err != nil {
		t.Fatal(done, err)
	}
	if w.linked(user) != 0 || w.disc.has(user) {
		t.Fatal("still linked, or still wearing the role")
	}
	if n := w.one(`SELECT balance FROM player_points WHERE guild_id=$1 AND player_id=$2`, w.GuildRowID, player); n != 777 {
		t.Fatalf("points changed: %d", n)
	}
	if n := w.one(`SELECT COUNT(*) FROM players WHERE id=$1`, player); n != 1 {
		t.Fatal("the player is gone")
	}
	ev, _ := w.svc.Events(w.ctx(), w.GuildRowID, user, 10)
	if len(ev) != 2 || ev[0].Event != "UNLINKED" || ev[1].Event != "LINKED" {
		t.Fatalf("%+v", ev)
	}
}

func TestIdentityReplayAndExpiry(t *testing.T) {
	w := newIdentityWorld(t, nil)
	player, dayz := w.newPlayer()
	user := w.user()
	c := w.start(user, player)
	// Gestures from before the check existed count for nothing, even in the right order.
	for i, s := range c.Steps {
		w.emote(dayz, s, c.CreatedAt.Add(-10*time.Minute+time.Duration(i)*time.Second))
	}
	if got, _ := w.repo.LatestChallenge(w.ctx(), w.GuildRowID, user); got.StepIndex != 0 || got.Status != linking.ChallengeOpen {
		t.Fatalf("%+v", got)
	}
	o := w.pass(c, dayz)
	if !o.Linked {
		t.Fatal("not linked")
	}
	// The same lines read again after a restart change nothing, and a used check can't be used twice.
	_, _ = w.svc.Unlink(w.ctx(), w.GuildRowID, user, user)
	for i, s := range c.Steps {
		if out := w.emote(dayz, s, c.CreatedAt.Add(time.Duration(i+1)*time.Second)); len(out) != 0 {
			t.Fatal("a finished check moved again")
		}
	}
	if w.linked(user) != 0 {
		t.Fatal("a finished check linked again")
	}
	late := w.start(user, player)
	for _, s := range late.Steps {
		w.emote(dayz, s, late.ExpiresAt.Add(time.Second))
	}
	if got, _ := w.repo.LatestChallenge(w.ctx(), w.GuildRowID, user); got.Status != linking.ChallengeExpired || w.linked(user) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestIdentityLimits(t *testing.T) {
	w := newIdentityWorld(t, nil)
	player, _ := w.newPlayer()
	user := w.user()
	for i := 0; i < linking.ChallengesPerPlayer; i++ {
		w.start(user, player)
	}
	if _, err := w.svc.Start(w.ctx(), w.GuildRowID, user, player, linking.PlatformPlayStation); !errors.Is(err, linking.ErrTooManyTries) {
		t.Fatal(err)
	}
	if n := w.one(`SELECT COUNT(*) FROM identity_challenges WHERE discord_user_id=$1 AND status='OPEN'`, user); n != 1 {
		t.Fatalf("%d open checks", n)
	}
	// One member's tries never lock the owner out.
	w.start(w.user(), player)
	// Two presses at once can't pass the limit.
	racer := w.user()
	other, _ := w.newPlayer()
	var ok atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := w.svc.Start(w.ctx(), w.GuildRowID, racer, other, linking.PlatformPlayStation); err == nil {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != linking.ChallengesPerPlayer {
		t.Fatalf("%d checks started", ok.Load())
	}
}

// Two members ask for one player at the same moment, both with a valid proof: one gets it, the
// other becomes a request for staff.
func TestIdentityConcurrentClaims(t *testing.T) {
	w := newIdentityWorld(t, nil)
	for round := 0; round < 5; round++ {
		player, dayz := w.newPlayer()
		a, b := w.user(), w.user()
		ca, cb := w.start(a, player), w.start(b, player)
		// Both are one gesture from done.
		w.exec(`UPDATE identity_challenges SET step_index=3, steps=ARRAY['EmoteHeart','EmoteThumb','EmoteSalute','EmoteClap'], last_step_at=created_at WHERE id=ANY($1)`, []int64{ca.ID, cb.ID})
		var wg sync.WaitGroup
		var linked, asked atomic.Int64
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				out, err := w.repo.ApplyEmote(w.ctx(), w.GuildRowID, w.ServerRowID, dayz, "EmoteClap", cb.CreatedAt.Add(3*time.Second))
				if err != nil {
					t.Error(err)
				}
				for _, o := range out {
					if o.Linked {
						linked.Add(1)
					}
					if o.Review != nil {
						asked.Add(1)
					}
				}
			}()
		}
		wg.Wait()
		if linked.Load() != 1 || asked.Load() != 1 {
			t.Fatalf("linked %d, asked staff %d", linked.Load(), asked.Load())
		}
		if n := w.one(`SELECT COUNT(*) FROM player_links WHERE player_id=$1 AND status='VERIFIED'`, player); n != 1 {
			t.Fatalf("%d owners", n)
		}
	}
}

func TestIdentityRecoveryNeedsStaff(t *testing.T) {
	w := newIdentityWorld(t, nil)
	player, dayz := w.newPlayer()
	thief, owner, staff := w.user(), w.user(), w.user()
	// A claim from before this existed: by name only.
	w.exec(`INSERT INTO player_links(guild_id,player_id,discord_user_id,status,verified_at) VALUES($1,$2,$3,'VERIFIED',NOW())`, w.GuildRowID, player, thief)
	w.disc.roles[thief] = true
	w.exec(`INSERT INTO player_points(guild_id,player_id,balance) VALUES($1,$2,500)`, w.GuildRowID, player)
	o := w.prove(owner, player, dayz)
	if o.Linked || o.Review == nil || !o.Review.Proven || o.Review.Kind != linking.ReviewRecover || w.linked(thief) != player {
		t.Fatalf("a claimed player moved without staff: %+v", o)
	}
	if _, err := w.svc.Decide(w.ctx(), w.GuildRowID, o.Review.ID, owner, true); !errors.Is(err, linking.ErrOwnReview) {
		t.Fatalf("approved their own request: %v", err)
	}
	other := newIdentityWorld(t, nil)
	if _, err := other.svc.Decide(w.ctx(), other.GuildRowID, o.Review.ID, staff, true); !errors.Is(err, linking.ErrReviewClosed) {
		t.Fatalf("staff of another community answered it: %v", err)
	}
	if _, err := w.svc.Start(w.ctx(), w.GuildRowID, owner, player, linking.PlatformPlayStation); !errors.Is(err, linking.ErrReviewOpen) {
		t.Fatal(err)
	}
	if _, err := w.svc.Decide(w.ctx(), w.GuildRowID, o.Review.ID, staff, true); err != nil {
		t.Fatal(err)
	}
	if w.linked(owner) != player || w.linked(thief) != 0 || w.disc.has(thief) || !w.disc.has(owner) {
		t.Fatal("the recovery did not go through completely")
	}
	if n := w.one(`SELECT balance FROM player_points WHERE guild_id=$1 AND player_id=$2`, w.GuildRowID, player); n != 500 {
		t.Fatal("points changed")
	}
	if _, err := w.svc.Decide(w.ctx(), w.GuildRowID, o.Review.ID, staff, false); !errors.Is(err, linking.ErrReviewClosed) {
		t.Fatalf("answered twice: %v", err)
	}
}

func TestIdentityStaffVerifyAndStaleApproval(t *testing.T) {
	w := newIdentityWorld(t, nil)
	player, dayz := w.newPlayer()
	a, b, staff := w.user(), w.user(), w.user()
	r, err := w.svc.AskStaff(w.ctx(), w.GuildRowID, w.ServerRowID, a, player, linking.PlatformPlayStation)
	if err != nil || r.Proven || r.Kind != linking.ReviewVerify {
		t.Fatalf("%+v %v", r, err)
	}
	// While it waits, b proves the player in game. Approving the old request must not take it from b.
	if !w.prove(b, player, dayz).Linked {
		t.Fatal("b not linked")
	}
	if _, err := w.svc.Decide(w.ctx(), w.GuildRowID, r.ID, staff, true); !errors.Is(err, linking.ErrPlayerClaimed) {
		t.Fatalf("%v", err)
	}
	if w.linked(b) != player {
		t.Fatal("b lost the player")
	}
	free, _ := w.newPlayer()
	if err := w.svc.Cancel(w.ctx(), w.GuildRowID, a); err != nil {
		t.Fatal(err)
	}
	r, err = w.svc.AskStaff(w.ctx(), w.GuildRowID, w.ServerRowID, a, free, linking.PlatformPlayStation)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.Decide(w.ctx(), w.GuildRowID, r.ID, staff, true); err != nil {
		t.Fatal(err)
	}
	l, _ := w.repo.IdentityLink(w.ctx(), w.GuildRowID, a)
	if l == nil || l.Method != linking.MethodStaff {
		t.Fatalf("%+v", l)
	}
	if n := w.one(`SELECT COUNT(*) FROM identity_passports WHERE discord_user_id=$1`, a); n != 0 {
		t.Fatal("staff approval issued a passport for other communities")
	}
}

func TestIdentityChangeKeepsBothPlayersApart(t *testing.T) {
	w := newIdentityWorld(t, nil)
	p1, d1 := w.newPlayer()
	p2, d2 := w.newPlayer()
	p3, d3 := w.newPlayer()
	p4, _ := w.newPlayer()
	discordID := w.user()
	u, err := NewUserRepository(w.repo.pool).UpsertDiscordUser(w.ctx(), AppUser{DiscordUserID: discordID, DiscordUsername: "x"})
	if err != nil {
		t.Fatal(err)
	}
	w.prove(discordID, p1, d1)
	var faction int64
	slug := fmt.Sprintf("f-%d", time.Now().UnixNano())
	if err := w.repo.pool.QueryRow(w.ctx(), `INSERT INTO hub_factions(organization_id,installation_id,game_server_id,name,tag,slug,created_by_user_id) VALUES($1,$2,$3,'F','FF',$4,$5) RETURNING id`, w.OrgID, w.InstallationID, w.ServerRowID, slug, u.ID).Scan(&faction); err != nil {
		t.Fatal(err)
	}
	w.exec(`INSERT INTO hub_faction_members(faction_id,installation_id,user_id,player_id,role_key) VALUES($1,$2,$3,$4,'LEADER')`, faction, w.InstallationID, u.ID, p1)
	seat := func() int64 {
		return w.one(`SELECT COALESCE(player_id,0) FROM hub_faction_members WHERE faction_id=$1`, faction)
	}
	w.exec(`INSERT INTO player_points(guild_id,player_id,balance) VALUES($1,$2,10),($1,$3,20)`, w.GuildRowID, p1, p2)
	if !w.prove(discordID, p2, d2).Linked || w.linked(discordID) != p2 || seat() != p2 {
		t.Fatalf("link %d seat %d, want %d", w.linked(discordID), seat(), p2)
	}
	if w.one(`SELECT balance FROM player_points WHERE player_id=$1`, p1) != 10 || w.one(`SELECT balance FROM player_points WHERE player_id=$1`, p2) != 20 {
		t.Fatal("points moved between players")
	}
	if n := w.one(`SELECT COUNT(*) FROM player_links WHERE guild_id=$1 AND discord_user_id=$2`, w.GuildRowID, discordID); n != 1 {
		t.Fatal("two links")
	}
	// p1 and p2 in one day; a third different player is refused.
	if _, err := w.svc.Start(w.ctx(), w.GuildRowID, discordID, p3, linking.PlatformPlayStation); !errors.Is(err, linking.ErrTooManyChanges) {
		t.Fatal(err)
	}
	_, _ = w.svc.Unlink(w.ctx(), w.GuildRowID, discordID, discordID)
	if seat() != 0 || w.one(`SELECT COUNT(*) FROM hub_faction_members WHERE faction_id=$1`, faction) != 1 {
		t.Fatal("unlinking should empty the seat's player and keep the seat")
	}
	_, _ = d3, p4
}

func TestIdentityPassports(t *testing.T) {
	trusted := map[int64]bool{}
	trust := func(org int64) bool { return trusted[org] }
	a, b := newIdentityWorld(t, trust), newIdentityWorld(t, trust)
	user := a.user()
	pa, dayz := a.newPlayer()
	pb := b.player(dayz, "OtherName")
	a.exec(`INSERT INTO player_points(guild_id,player_id,balance) VALUES($1,$2,1000)`, a.GuildRowID, pa)
	if !a.prove(user, pa, dayz).Linked {
		t.Fatal("not linked")
	}
	list, err := b.svc.Passports(b.ctx(), b.GuildRowID, user)
	if err != nil || len(list) != 1 || list[0].Trusted || list[0].PlayerID != pb {
		t.Fatalf("%+v %v", list, err)
	}
	// A community can't decide for another one who somebody is.
	if err := b.svc.UsePassport(b.ctx(), b.GuildRowID, user, list[0].ID); !errors.Is(err, linking.ErrPassportNotUsable) {
		t.Fatalf("an untrusted passport was accepted: %v", err)
	}
	trusted[a.OrgID] = true
	if err := b.svc.UsePassport(b.ctx(), b.GuildRowID, b.user(), list[0].ID); !errors.Is(err, linking.ErrPassportNotUsable) {
		t.Fatalf("someone else used the passport: %v", err)
	}
	if err := b.svc.UsePassport(b.ctx(), b.GuildRowID, user, list[0].ID); err != nil {
		t.Fatal(err)
	}
	if b.linked(user) != pb || a.linked(user) != pa {
		t.Fatal("wrong players")
	}
	if n := b.one(`SELECT COALESCE(SUM(balance),0) FROM player_points WHERE guild_id=$1`, b.GuildRowID); n != 0 {
		t.Fatal("points crossed communities")
	}
	// Another organization can't take the passport away by attesting it for someone else.
	rival := b.user()
	b.exec(`UPDATE player_links SET status='UNLINKED' WHERE guild_id=$1 AND discord_user_id=$2`, b.GuildRowID, user)
	if !b.prove(rival, pb, dayz).Linked {
		t.Fatal("rival not linked in b")
	}
	if n := a.one(`SELECT COUNT(*) FROM identity_passports WHERE discord_user_id=$1 AND organization_id=$2 AND revoked_at IS NULL`, user, a.OrgID); n != 1 {
		t.Fatal("the passport of organization a is gone")
	}
	if list, _ := b.svc.Passports(b.ctx(), b.GuildRowID, user); len(list) != 0 {
		t.Fatalf("a passport for a player who belongs to someone else is offered: %+v", list)
	}
	if n, err := a.svc.Forget(a.ctx(), user); err != nil || n != 1 || a.linked(user) != 0 {
		t.Fatal(n, err)
	}
	if n := a.one(`SELECT COUNT(*) FROM identity_passports WHERE discord_user_id=$1 AND revoked_at IS NULL`, user); n != 0 {
		t.Fatal("passports survived")
	}
}

func TestIdentityStaffUnlinkWithdrawsPassport(t *testing.T) {
	w := newIdentityWorld(t, nil)
	player, dayz := w.newPlayer()
	user := w.user()
	w.prove(user, player, dayz)
	p, _ := w.svc.Player(w.ctx(), w.GuildRowID, player)
	if _, err := w.links.UnlinkPlayer(w.ctx(), w.GuildRowID, p.Gamertag); err != nil {
		t.Fatal(err)
	}
	if list, _ := w.svc.Passports(w.ctx(), w.GuildRowID, user); len(list) != 0 || w.linked(user) != 0 {
		t.Fatalf("%+v", list)
	}
}

func TestIdentityFailedSyncIsRetriedAlone(t *testing.T) {
	w := newIdentityWorld(t, nil)
	player, dayz := w.newPlayer()
	user := w.user()
	w.disc.failRole.Store(true)
	w.disc.fails.Store(true)
	w.prove(user, player, dayz)
	w.svc.Deliver(w.ctx(), w.GuildRowID, user)
	l, _ := w.repo.IdentityLink(w.ctx(), w.GuildRowID, user)
	if l == nil || l.RoleSync != linking.RoleSyncFailed || l.Nickname != linking.SyncFailed {
		t.Fatalf("a Discord failure must not undo the link: %+v", l)
	}
	w.disc.fails.Store(false)
	w.exec(`UPDATE identity_sync_steps SET last_attempt_at=NOW()-INTERVAL '1 hour', updated_at=NOW()-INTERVAL '1 hour' WHERE guild_id=$1`, w.GuildRowID)
	if err := w.svc.RetrySync(w.ctx(), w.GuildRowID, 10); err != nil {
		t.Fatal(err)
	}
	l, _ = w.repo.IdentityLink(w.ctx(), w.GuildRowID, user)
	if l.Nickname != linking.SyncDone || l.RoleSync != linking.RoleSyncFailed {
		t.Fatalf("%+v", l)
	}
	w.disc.failRole.Store(false)
	if err := w.svc.Resync(w.ctx(), w.GuildRowID, user); err != nil {
		t.Fatal(err)
	}
	if l, _ = w.repo.IdentityLink(w.ctx(), w.GuildRowID, user); l.RoleSync != linking.RoleSyncAssigned {
		t.Fatalf("%+v", l)
	}
	w.disc.fails.Store(true)
	_, _ = w.svc.Unlink(w.ctx(), w.GuildRowID, user, user)
	if !w.disc.has(user) {
		t.Fatal("test is wrong")
	}
	w.disc.fails.Store(false)
	w.exec(`UPDATE identity_sync_steps SET last_attempt_at=NOW()-INTERVAL '1 hour', updated_at=NOW()-INTERVAL '1 hour' WHERE guild_id=$1`, w.GuildRowID)
	_ = w.svc.RetrySync(w.ctx(), w.GuildRowID, 10)
	if w.disc.has(user) {
		t.Fatal("the role was never taken back")
	}
}

func TestIdentityWrongPlatform(t *testing.T) {
	w := newIdentityWorld(t, nil)
	player, _ := w.newPlayer()
	p, _ := w.svc.Player(w.ctx(), w.GuildRowID, player)
	var wrong *linking.WrongPlatformError
	if _, err := w.svc.Find(w.ctx(), w.GuildRowID, w.user(), linking.PlatformXbox, p.Gamertag); !errors.As(err, &wrong) || wrong.Other != linking.PlatformPlayStation {
		t.Fatal(err)
	}
}

// The log can arrive long after the gestures were made. They count by when they were made, for as
// long as LogGrace, and never when they were made after the time was up.
func TestIdentityLateLog(t *testing.T) {
	w := newIdentityWorld(t, nil)
	for _, x := range []struct {
		name  string
		since time.Duration // since the time for gestures ended
		made  time.Duration // when they were made, after the start
		links bool
	}{
		{"31 minutes late", 31 * time.Minute, time.Minute, true},
		{"just inside the wait", linking.LogGrace - time.Minute, time.Minute, true},
		{"after the wait", linking.LogGrace + time.Minute, time.Minute, false},
		{"made after the time was up", 31 * time.Minute, linking.ChallengeFor + time.Second, false},
	} {
		t.Run(x.name, func(t *testing.T) {
			player, dayz := w.newPlayer()
			user := w.user()
			c := w.start(user, player)
			w.exec(`UPDATE identity_challenges SET created_at=created_at-make_interval(secs => $2), expires_at=expires_at-make_interval(secs => $2) WHERE id=$1`, c.ID, (linking.ChallengeFor + x.since).Seconds())
			c, err := w.repo.LatestChallenge(w.ctx(), w.GuildRowID, user)
			if err != nil {
				t.Fatal(err)
			}
			for i, s := range c.Steps {
				w.emote(dayz, s, c.CreatedAt.Add(x.made+time.Duration(i)*time.Second))
			}
			want := int64(0)
			if x.links {
				want = player
			}
			if got := w.linked(user); got != want {
				t.Fatalf("linked to %d, want %d", got, want)
			}
		})
	}
}

// Linking by playtime: a name alone is not enough, a player of someone else is never taken, a proof
// the member already gave is kept, and two members at once can't both get the player.
func TestIdentityLinkPlayed(t *testing.T) {
	w := newIdentityWorld(t, nil)
	link := func(user string, player int64) error {
		return w.svc.LinkPlayed(w.ctx(), w.GuildRowID, user, player, linking.PlatformPlayStation)
	}
	play := func(player int64, seconds int) {
		if _, err := w.repo.pool.Exec(w.ctx(), `UPDATE player_server_activity SET total_observed_seconds=$2, currently_connected=FALSE, last_observed_at=NULL WHERE player_id=$1`, player, seconds); err != nil {
			t.Fatal(err)
		}
	}
	player, _ := w.newPlayer()
	user := w.user()
	play(player, 299)
	if err := link(user, player); !errors.Is(err, linking.ErrPlaytimeRequired) || w.linked(user) != 0 {
		t.Fatal(err)
	}
	play(player, 300)
	if err := link(user, player); err != nil || w.linked(user) != player {
		t.Fatal(err)
	}
	l, _ := w.repo.IdentityLink(w.ctx(), w.GuildRowID, user)
	if l.Method != "" || l.Strong() || !w.disc.has(user) || w.disc.nick[user] == "" {
		t.Fatalf("%+v", l)
	}
	if n := w.one(`SELECT COUNT(*) FROM player_links WHERE discord_user_id=$1 AND verification_method IS NULL`, user); n != 1 {
		t.Fatal("the link looks proven")
	}
	if n := w.one(`SELECT COUNT(*) FROM identity_passports WHERE discord_user_id=$1`, user); n != 0 {
		t.Fatal("playtime issued a passport")
	}
	if err := link(w.user(), player); !errors.Is(err, linking.ErrPlayerClaimed) || w.linked(user) != player {
		t.Fatal("a held player was taken", err)
	}

	// A proven link stays proven.
	proven, dayz := w.newPlayer()
	owner := w.user()
	w.pass(w.start(owner, proven), dayz)
	play(proven, 900)
	if err := link(owner, proven); err != nil {
		t.Fatal(err)
	}
	if l, _ := w.repo.IdentityLink(w.ctx(), w.GuildRowID, owner); l == nil || l.Method != linking.MethodInGame {
		t.Fatalf("%+v", l)
	}

	// Two different players a day, then no more.
	hopper := w.user()
	for n := 0; n <= linking.ChangesPerDay; n++ {
		p, _ := w.newPlayer()
		play(p, 900)
		if err := link(hopper, p); (n < linking.ChangesPerDay) != (err == nil) || (err != nil && !errors.Is(err, linking.ErrTooManyChanges)) {
			t.Fatal(n, err)
		}
	}

	raced, _ := w.newPlayer()
	play(raced, 900)
	var won atomic.Int64
	var wg sync.WaitGroup
	for n := 0; n < 8; n++ {
		u := w.user()
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := link(u, raced); err == nil {
				won.Add(1)
			} else if !errors.Is(err, linking.ErrPlayerClaimed) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if won.Load() != 1 {
		t.Fatalf("%d members got one player", won.Load())
	}
}
