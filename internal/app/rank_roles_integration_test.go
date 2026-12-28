//go:build integration

package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/featureflags"
	"github.com/yourname/dayz-killfeed/internal/linking"
	"github.com/yourname/dayz-killfeed/internal/onboarding"
	"github.com/yourname/dayz-killfeed/internal/ranked"
	"github.com/yourname/dayz-killfeed/internal/rankroles"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// fakeRankDiscord is a Discord server that keeps roles like the real one, for concurrent use.
type fakeRankDiscord struct {
	mu       sync.Mutex
	f        fakeOnbDiscord
	features []discordgo.GuildFeature
	next     int
	reads    int
	log      []string              // "+user role" and "-user role", in order
	fail     func(op string) error // op is "add", "remove", "create", "edit", "list", "member"
	onMember func(userID string)   // runs inside a member read, outside the lock
	icons    map[string]string
	ordered  int
}

func (d *fakeRankDiscord) check(op string) error {
	if d.fail != nil {
		return d.fail(op)
	}
	return nil
}
func (d *fakeRankDiscord) Member(g, u string) (*discordgo.Member, error) {
	d.mu.Lock()
	if u != "bot" {
		d.reads++
	}
	hook, err := d.onMember, d.check("member")
	var m *discordgo.Member
	if err == nil {
		m, err = d.f.Member(g, u)
	}
	d.mu.Unlock()
	if hook != nil && u != "bot" {
		hook(u)
	}
	return m, err
}
func (d *fakeRankDiscord) Members(g, after string, n int) ([]*discordgo.Member, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.check("list"); err != nil {
		return nil, err
	}
	return d.f.Members(g, after, n)
}
func (d *fakeRankDiscord) Roles(g string) ([]*discordgo.Role, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := []*discordgo.Role{}
	for _, r := range d.f.roles {
		c := *r
		out = append(out, &c)
	}
	return out, d.f.down
}
func (d *fakeRankDiscord) AddRole(g, u, r string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.check("add"); err != nil {
		return err
	}
	d.log = append(d.log, "+"+u+" "+r)
	return d.f.AddRole(g, u, r)
}
func (d *fakeRankDiscord) RemoveRole(g, u, r string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.check("remove"); err != nil {
		return err
	}
	d.log = append(d.log, "-"+u+" "+r)
	return d.f.RemoveRole(g, u, r)
}
func (d *fakeRankDiscord) BotID() string { return "bot" }
func (d *fakeRankDiscord) Guild(g string) (*discordgo.Guild, error) {
	return &discordgo.Guild{ID: g, Features: d.features}, d.f.down
}
func (d *fakeRankDiscord) CreateRole(_ string, p *discordgo.RoleParams) (*discordgo.Role, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.check("create"); err != nil {
		return nil, err
	}
	d.next++
	for _, r := range d.f.roles {
		r.Position++
	}
	r := &discordgo.Role{ID: fmt.Sprintf("6000000000000001%02d", d.next), Name: p.Name, Position: 1, Color: *p.Color, Permissions: *p.Permissions}
	d.f.roles = append(d.f.roles, r)
	d.icon(r.ID, p)
	return r, nil
}
func (d *fakeRankDiscord) icon(id string, p *discordgo.RoleParams) {
	if p.Icon != nil {
		if d.icons == nil {
			d.icons = map[string]string{}
		}
		d.icons[id] = *p.Icon
	}
}
func (d *fakeRankDiscord) EditRole(_, id string, p *discordgo.RoleParams) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.check("edit"); err != nil {
		return err
	}
	for _, r := range d.f.roles {
		if r.ID == id {
			r.Color = *p.Color
			if p.Name != "" || p.Permissions != nil {
				return errors.New("an edit must not rename a role or change its permissions")
			}
		}
	}
	d.icon(id, p)
	return nil
}
func (d *fakeRankDiscord) OrderRoles(string, []*discordgo.Role) error { d.ordered++; return nil }

func (d *fakeRankDiscord) held(u string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.f.members[u].Roles)
}
func (d *fakeRankDiscord) role(id string) *discordgo.Role {
	for _, r := range d.f.roles {
		if r.ID == id {
			return r
		}
	}
	return nil
}
func (d *fakeRankDiscord) drop(id string) {
	d.f.roles = slices.DeleteFunc(d.f.roles, func(r *discordgo.Role) bool { return r.ID == id })
	for _, m := range d.f.members {
		m.Roles = slices.DeleteFunc(m.Roles, func(x string) bool { return x == id })
	}
}

func rankRoleID(t ranked.Tier) string {
	return fmt.Sprintf("60000000000000000%d", slices.Index(rankroles.Tiers, t))
}

const (
	rrStaff, rrFaction, rrBooster = "700000000000000001", "700000000000000002", "700000000000000003"
)

type rankRoleWorld struct {
	*rpBoostWorld
	d         *fakeRankDiscord
	ctx       context.Context
	flags     *memFlagStore
	refreshed int
}

// newRankRoleWorld is a Discord server with a season, all seven roles and rank roles switched on.
func newRankRoleWorld(t *testing.T) *rankRoleWorld {
	t.Helper()
	w := &rankRoleWorld{rpBoostWorld: newRPBoostWorld(t, true), ctx: context.Background(), d: &fakeRankDiscord{f: fakeOnbDiscord{members: map[string]*discordgo.Member{}}}}
	w.d.f.roles = []*discordgo.Role{{ID: "botrole", Position: 50, Permissions: discordgo.PermissionManageRoles}, {ID: rrStaff, Name: "Staff", Position: 40, Permissions: discordgo.PermissionBanMembers},
		{ID: rrFaction, Name: "Wolves", Position: 30}, {ID: rrBooster, Name: "Booster", Position: 29, Managed: true}, {ID: onbMember, Name: "Member", Position: 28}, {ID: onbLinked, Name: "Linked", Position: 27}}
	for i, tier := range rankroles.Tiers {
		w.d.f.roles = append(w.d.f.roles, &discordgo.Role{ID: rankRoleID(tier), Name: "Rank " + string(tier), Position: 10 + i})
	}
	w.d.f.join("bot", "botrole")
	w.d.f.members["bot"].User.Bot = true
	pool := w.a.DB.Pool
	w.flags = &memFlagStore{rows: []featureflags.Override{{InstallationID: w.f.InstallationID, Flag: featureflags.RankRoles, Enabled: true}}}
	w.a.FeatureFlags = featureflags.New(w.flags, 0)
	w.a.Identities = repository.NewIdentityRepository(pool)
	w.a.Onboarding = repository.NewOnboardingRepository(pool)
	w.a.RankRoles = repository.NewRankRoleRepository(pool)
	w.a.setupStore = onbSetup{}
	w.a.rankBoardsRefresh = func(int64) { w.refreshed++ }
	w.flagsChanged()
	w.restart()
	// Other tests share the database; only this server's settings may be on.
	w.exec(`UPDATE rank_role_settings SET enabled=FALSE`)
	w.enable(true)
	return w
}

func (w *rankRoleWorld) flagsChanged() {
	w.t.Helper()
	if err := w.a.FeatureFlags.Refresh(w.ctx); err != nil {
		w.t.Fatal(err)
	}
}

// restart is a new process: everything held in memory is gone.
func (w *rankRoleWorld) restart() {
	w.a.rankRoles = rankRoleWorker{api: w.d, wake: make(chan struct{}, 1)}
}

func (w *rankRoleWorld) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.a.DB.Pool.Exec(w.ctx, sql, args...); err != nil {
		w.t.Fatal(err)
	}
}

func (w *rankRoleWorld) settings() rankroles.Settings {
	w.t.Helper()
	s, err := w.a.RankRoles.Settings(w.ctx, w.guildID)
	if err != nil {
		w.t.Fatal(err)
	}
	return s
}

func (w *rankRoleWorld) enable(on bool) {
	w.t.Helper()
	s := w.settings()
	s.ServerID, s.Enabled = w.serverID, on
	for _, tier := range rankroles.Tiers {
		s.Roles[tier] = rankroles.TierRole{Tier: tier, RoleID: rankRoleID(tier)}
	}
	if err := w.a.RankRoles.Save(w.ctx, s, "test"); err != nil {
		w.t.Fatal(err)
	}
}

func (w *rankRoleWorld) link(user string, player int64) {
	w.t.Helper()
	w.exec(`INSERT INTO player_links(guild_id,player_id,discord_user_id,status) VALUES($1,$2,$3,'VERIFIED')`, w.guildID, player, user)
}

// linked is a member of the Discord server with a linked player.
func (w *rankRoleWorld) linked(user string, roles ...string) int64 {
	w.t.Helper()
	w.d.f.join(user, roles...)
	p := w.newPlayer(user)
	w.link(user, p)
	return p
}

// earn records kills of 100 RP each through the ranked engine.
func (w *rankRoleWorld) earn(player int64, kills int) {
	w.t.Helper()
	for range kills {
		if got := w.kill(player, w.newPlayer("Prey"), time.Now().UTC()); got.Amount != 100 {
			w.t.Fatalf("award: %+v", got)
		}
	}
}

func (w *rankRoleWorld) pass() { w.t.Helper(); w.a.rankRolePass(w.ctx, nil) }

// sweep makes the hourly comparison with Discord due and runs it.
func (w *rankRoleWorld) sweep() { w.t.Helper(); w.a.rankRoles.sweepNow(w.guildID); w.pass() }

// ripe ends every wait after a failure.
func (w *rankRoleWorld) ripe() {
	w.exec(`UPDATE rank_role_members SET retry_at=NOW()-INTERVAL '1 second' WHERE guild_id=$1 AND retry_at IS NOT NULL`, w.guildID)
}

func (w *rankRoleWorld) want(when, user string, roles ...string) {
	w.t.Helper()
	got := w.d.held(user)
	slices.Sort(got)
	slices.Sort(roles)
	if !slices.Equal(got, roles) {
		w.t.Fatalf("%s: %s holds %v, want %v", when, user, got, roles)
	}
}

func (w *rankRoleWorld) lastError(user string) string {
	w.t.Helper()
	m, err := w.a.RankRoles.Member(w.ctx, w.settings(), user)
	if err != nil {
		w.t.Fatal(err)
	}
	return m.LastError
}

func TestRankRolesFollowTheRankPostgres(t *testing.T) {
	w := newRankRoleWorld(t)
	p := w.linked("u1", rrStaff, rrFaction, rrBooster)
	w.pass()
	w.want("unranked", "u1", rrStaff, rrFaction, rrBooster)

	kills := 0
	for i, tier := range rankroles.Tiers { // 100, 300, 600, 1000, 1500, 2100, 2800 RP
		target := []int{1, 3, 6, 10, 15, 21, 28}[i]
		w.earn(p, target-kills)
		kills = target
		w.pass()
		w.want("promotion", "u1", rrStaff, rrFaction, rrBooster, rankRoleID(tier))
		progress, err := w.a.Ranked.ServerPlayerProgress(w.ctx, w.guildID, w.serverID, p)
		if err != nil || progress.Tier != tier {
			t.Fatalf("the engine says %s (%v), the role %s", progress.Tier, err, tier)
		}
	}
	// The new role is given before the old one is taken.
	if got := w.d.log[1:3]; !strings.HasPrefix(got[0], "+") || !strings.HasPrefix(got[1], "-") {
		t.Fatalf("order: %v", got)
	}
	// Nothing changed: Discord is neither read nor written.
	writes, reads := w.d.f.writes, w.d.reads
	w.pass()
	w.pass()
	if w.d.f.writes != writes || w.d.reads != reads {
		t.Fatal("a settled member was asked about again")
	}
	if w.refreshed == 0 {
		t.Fatal("the ranks panel and leaderboard were not refreshed")
	}

	// A new season puts everybody back to Unranked: the only way down the engine has.
	if _, err := w.a.Ranked.StartServerSeason(w.ctx, w.guildID, w.serverID, 100, ranked.Thresholds{100, 300, 600, 1000, 1500, 2100, 2800}, 0, true, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	w.pass()
	w.want("demotion to unranked", "u1", rrStaff, rrFaction, rrBooster)
	w.earn(p, 3)
	w.pass()
	w.want("new season", "u1", rrStaff, rrFaction, rrBooster, rankRoleID(ranked.Bronze))
	// Higher thresholds in a new season are followed too, without the engine's rules being copied here.
	w.exec(`UPDATE ranked_seasons SET thresholds='{200,900,1000,1100,1500,2100,2800}' WHERE server_id=$1 AND status='ACTIVE'`, w.serverID)
	w.pass()
	w.want("demotion by one rank", "u1", rrStaff, rrFaction, rrBooster, rankRoleID(ranked.Rookie))
}

func TestRankRolesSyncExistingPlayersPostgres(t *testing.T) {
	w := newRankRoleWorld(t)
	w.enable(false)
	gold, rookie := w.linked("gold", rankRoleID(ranked.Silver), rankRoleID(ranked.Bronze), rrStaff), w.linked("rookie")
	w.linked("none", rankRoleID(ranked.Master))
	w.d.f.join("guest", rrFaction, rankRoleID(ranked.Diamond))
	w.earn(gold, 10)
	w.earn(rookie, 1)
	w.pass()
	if w.d.f.writes != 0 {
		t.Fatal("switched off, but roles changed")
	}
	w.enable(true)
	w.pass()
	w.want("outdated and duplicate roles", "gold", rrStaff, rankRoleID(ranked.Gold))
	w.want("missing role", "rookie", rankRoleID(ranked.Rookie))
	w.want("a rank that was not earned", "none")
	w.want("somebody without a linked account", "guest", rrFaction, rankRoleID(ranked.Diamond))
	if s := w.settings(); s.Strays != 1 || s.SweptAt == nil {
		t.Fatalf("strays: %+v", s)
	}
	// Changed by hand in Discord: the hourly comparison puts it right.
	w.d.f.members["gold"].Roles = []string{rrStaff, rankRoleID(ranked.Master)}
	w.d.f.members["rookie"].Roles = nil
	w.pass()
	w.want("before the comparison", "gold", rrStaff, rankRoleID(ranked.Master))
	w.sweep()
	w.want("after the comparison", "gold", rrStaff, rankRoleID(ranked.Gold))
	w.want("after the comparison", "rookie", rankRoleID(ranked.Rookie))
	// Switching off takes nobody's role.
	w.enable(false)
	w.earn(gold, 5)
	w.sweep()
	w.want("switched off", "gold", rrStaff, rankRoleID(ranked.Gold))
}

func TestRankRolesUnreadableMemberListPostgres(t *testing.T) {
	w := newRankRoleWorld(t)
	p := w.linked("u1", rankRoleID(ranked.Gold))
	w.earn(p, 3)
	w.d.fail = func(op string) error {
		if op == "list" {
			return errors.New("missing intent")
		}
		return nil
	}
	w.pass()
	w.want("without the list", "u1", rankRoleID(ranked.Bronze))
	w.d.f.members["u1"].Roles = nil
	w.exec(`UPDATE rank_role_members SET checked_at=NOW()-INTERVAL '25 hours' WHERE guild_id=$1`, w.guildID)
	w.pass()
	w.want("the daily look", "u1", rankRoleID(ranked.Bronze))
}

func TestRankRolesRapidAndConcurrentChangesPostgres(t *testing.T) {
	w := newRankRoleWorld(t)
	p := w.linked("u1", rrStaff)
	w.earn(p, 1)
	w.pass()
	// Several promotions between two passes end in one change.
	w.earn(p, 14)
	before := len(w.d.log)
	w.pass()
	w.want("five ranks at once", "u1", rrStaff, rankRoleID(ranked.Platinum))
	if got := w.d.log[before:]; len(got) != 2 {
		t.Fatalf("more than one change: %v", got)
	}
	// The rank changes, and a moderator gives a role, while the member is being worked on.
	once := false
	w.d.onMember = func(string) {
		if once {
			return
		}
		once = true
		w.earn(p, 7)
		w.d.mu.Lock()
		w.d.f.members["u1"].Roles = append(w.d.f.members["u1"].Roles, rrFaction)
		w.d.mu.Unlock()
	}
	w.exec(`UPDATE rank_role_members SET checked_at=NULL WHERE guild_id=$1`, w.guildID)
	w.pass()
	w.d.onMember = nil
	w.pass()
	w.want("changed in the middle", "u1", rrStaff, rrFaction, rankRoleID(ranked.Diamond))

	// Two passes at once, as when leadership moves between processes, still end in one role.
	w.earn(p, 7)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { w.a.rankRolePass(w.ctx, nil) })
	}
	wg.Wait()
	got := w.d.held("u1")
	slices.Sort(got)
	if got = slices.Compact(got); !slices.Equal(got, []string{rankRoleID(ranked.Master), rrStaff, rrFaction}) {
		t.Fatalf("concurrent passes: %v", got)
	}
}

func TestRankRolesSurviveRestartsAndOutagesPostgres(t *testing.T) {
	w := newRankRoleWorld(t)
	p := w.linked("u1", rrStaff)
	w.earn(p, 3)
	w.pass()
	// Promoted while the bot was stopped: no event, no memory.
	w.earn(p, 3)
	w.restart()
	w.pass()
	w.want("after a restart", "u1", rrStaff, rankRoleID(ranked.Silver))

	// Discord down altogether.
	w.earn(p, 4)
	w.d.f.down = errors.New("connection refused")
	w.pass()
	w.pass()
	w.d.f.down = nil
	w.want("during the outage", "u1", rrStaff, rankRoleID(ranked.Silver))
	w.pass()
	w.want("after the outage", "u1", rrStaff, rankRoleID(ranked.Gold))

	// The new role is given, then taking the old one fails; the bot restarts before the next try.
	w.earn(p, 5)
	w.d.fail = func(op string) error {
		if op == "remove" {
			return errors.New("timeout")
		}
		return nil
	}
	w.pass()
	w.want("half done", "u1", rrStaff, rankRoleID(ranked.Gold), rankRoleID(ranked.Platinum))
	if !strings.Contains(w.lastError("u1"), "no connection to Discord") {
		t.Fatal(w.lastError("u1"))
	}
	reads := w.d.reads
	w.pass()
	if w.d.reads != reads {
		t.Fatal("retried before the wait was over")
	}
	w.d.fail = nil
	w.restart()
	w.ripe()
	w.pass()
	w.want("finished", "u1", rrStaff, rankRoleID(ranked.Platinum))
	if e := w.lastError("u1"); e != "" {
		t.Fatal(e)
	}

	// Three members in a row failing means Discord is down: the rest are left for later.
	for i := range 6 {
		w.earn(w.linked(fmt.Sprintf("m%d", i)), 1)
	}
	w.d.fail = func(op string) error {
		if op == "member" {
			return nil
		}
		if op == "add" {
			return errors.New("timeout")
		}
		return nil
	}
	reads = w.d.reads
	w.pass()
	if got := w.d.reads - reads; got != rankRoleGiveUp {
		t.Fatalf("asked Discord about %d members during an outage", got)
	}
	w.d.fail = nil
	w.ripe()
	w.pass()
	for i := range 6 {
		w.want("after the outage", fmt.Sprintf("m%d", i), rankRoleID(ranked.Rookie))
	}

	// No database: nothing happens in Discord.
	dead, cancel := context.WithCancel(w.ctx)
	cancel()
	writes := w.d.f.writes
	w.a.rankRolePass(dead, nil)
	if w.d.f.writes != writes {
		t.Fatal("a database outage changed a role")
	}
}

func TestRankRolesBrokenRolesPostgres(t *testing.T) {
	w := newRankRoleWorld(t)
	p := w.linked("u1")
	other := w.linked("u2")
	w.earn(p, 3)
	w.earn(other, 1)
	bronze := *w.d.role(rankRoleID(ranked.Bronze))

	// The role was deleted: a clear reason, nobody else is held up, and Discord isn't asked again.
	w.d.drop(bronze.ID)
	w.pass()
	w.want("role deleted", "u1")
	w.want("another rank", "u2", rankRoleID(ranked.Rookie))
	if e := w.lastError("u1"); !strings.Contains(e, "Bronze role") || !strings.Contains(e, "exist") {
		t.Fatal(e)
	}
	// Mapping a role again makes everybody due at once.
	w.d.f.roles = append(w.d.f.roles, &bronze)
	w.enable(true)
	w.pass()
	w.want("role back", "u1", bronze.ID)

	// Above Champion's own role.
	w.d.role(rankRoleID(ranked.Silver)).Position = 60
	w.earn(p, 3)
	w.pass()
	w.want("role above Champion", "u1", bronze.ID)
	if e := w.lastError("u1"); e == "" {
		t.Fatal("no reason given for the hierarchy")
	}
	w.d.role(rankRoleID(ranked.Silver)).Position = 12
	w.ripe()
	w.pass()
	w.want("hierarchy repaired", "u1", rankRoleID(ranked.Silver))

	// A role that got staff permissions since is not given any more.
	w.d.role(rankRoleID(ranked.Gold)).Permissions = discordgo.PermissionAdministrator
	w.earn(p, 4)
	w.pass()
	w.want("staff role", "u1", rankRoleID(ranked.Silver))

	// Another role is chosen for a rank: members move from the old one to the new one.
	w.d.f.roles = append(w.d.f.roles, &discordgo.Role{ID: "600000000000000099", Name: "New Rookie", Position: 9})
	s := w.settings()
	s.Roles[ranked.Rookie] = rankroles.TierRole{Tier: ranked.Rookie, RoleID: "600000000000000099"}
	if err := w.a.RankRoles.Save(w.ctx, s, "test"); err != nil {
		t.Fatal(err)
	}
	w.pass()
	w.want("role exchanged", "u2", "600000000000000099")

	// Gone from the Discord server, then back.
	delete(w.d.f.members, "u2")
	w.earn(other, 2)
	w.pass()
	if e := w.lastError("u2"); !strings.Contains(e, "not in the Discord server") {
		t.Fatal(e)
	}
	w.d.f.join("u2")
	if err := w.a.RankRoles.Recheck(w.ctx, w.guildID, "u2"); err != nil {
		t.Fatal(err)
	}
	w.pass()
	w.want("came back", "u2", bronze.ID)
}

func TestRankRolesFollowLinkAndAccessPostgres(t *testing.T) {
	w := newRankRoleWorld(t)
	p := w.linked("u1", rrStaff)
	w.earn(p, 3)
	w.pass()
	w.exec(`UPDATE player_links SET status='UNLINKED' WHERE guild_id=$1 AND discord_user_id='u1'`, w.guildID)
	w.pass()
	w.want("unlinked", "u1", rrStaff)
	var left int
	if err := w.a.DB.Pool.QueryRow(w.ctx, `SELECT COUNT(*) FROM rank_role_members WHERE guild_id=$1`, w.guildID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d records kept of an unlinked member (%v)", left, err)
	}
	// The player links to another Discord account: the rank goes with the player.
	w.d.f.join("u2")
	w.exec(`UPDATE player_links SET discord_user_id='u2',status='VERIFIED' WHERE guild_id=$1 AND player_id=$2`, w.guildID, p)
	w.pass()
	w.want("linked again", "u2", rankRoleID(ranked.Bronze))
	w.want("the earlier account", "u1", rrStaff)

	// Onboarding on: no rank before the member role, and none after it is taken.
	w.flags.rows = append(w.flags.rows, featureflags.Override{InstallationID: w.f.InstallationID, Flag: featureflags.MemberOnboarding, Enabled: true})
	w.flagsChanged()
	if err := w.a.Onboarding.SaveSettings(w.ctx, onboarding.Settings{GuildRowID: w.guildID, Mode: onboarding.ModeOn, MemberRoleID: onbMember}, "test"); err != nil {
		t.Fatal(err)
	}
	n := w.linked("new")
	w.earn(n, 3)
	w.pass()
	w.want("onboarding not finished", "new")
	w.d.f.members["new"].Roles = []string{onbMember}
	if err := w.a.RankRoles.Recheck(w.ctx, w.guildID, "new"); err != nil {
		t.Fatal(err)
	}
	w.pass()
	w.want("let in", "new", onbMember, rankRoleID(ranked.Bronze))
	w.d.f.members["new"].Roles = []string{rankRoleID(ranked.Bronze)}
	w.sweep()
	w.want("access taken", "new")
}

func TestRankRolesStayInTheirServerPostgres(t *testing.T) {
	w := newRankRoleWorld(t)
	p := w.linked("u1")
	w.earn(p, 1)
	// Another game server of the same Discord server, with its own season and a far better standing.
	var second int64
	if err := w.a.DB.Pool.QueryRow(w.ctx, `INSERT INTO game_servers(guild_id,provider,provider_service_id,game,platform,status,organization_id) VALUES($1,'NITRADO',$2,'dayz','PLAYSTATION','ACTIVE',$3) RETURNING id`,
		w.guildID, fmt.Sprintf("rr-%d", time.Now().UnixNano()), w.f.OrgID).Scan(&second); err != nil {
		t.Fatal(err)
	}
	if _, err := w.a.Ranked.StartServerSeason(w.ctx, w.guildID, second, 5000, ranked.Thresholds{100, 300, 600, 1000, 1500, 2100, 2800}, 0, false, time.Now().UTC().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	first := w.serverID
	w.serverID = second
	if got := w.kill(p, w.victim, time.Now().UTC()); got.Amount != 5000 {
		t.Fatalf("%+v", got)
	}
	w.serverID = first
	w.pass()
	w.want("the other server's RP", "u1", rankRoleID(ranked.Rookie))

	// Another Discord server with the same person: nothing is given there.
	var elsewhere int64
	if err := w.a.DB.Pool.QueryRow(w.ctx, `INSERT INTO guilds(discord_guild_id) VALUES($1) RETURNING id`, fmt.Sprintf("8%d", time.Now().UnixNano())).Scan(&elsewhere); err != nil {
		t.Fatal(err)
	}
	s, err := w.a.RankRoles.Settings(w.ctx, elsewhere)
	if err != nil || s.Enabled || len(s.RoleIDs()) != 0 {
		t.Fatalf("a server nobody switched on: %+v %v", s, err)
	}
	// Settings pointed at a game server of another Discord server give no rank from there.
	s.ServerID, s.Enabled = w.serverID, true
	s.Roles = w.settings().Roles
	if err := w.a.RankRoles.Save(w.ctx, s, "test"); err != nil {
		t.Fatal(err)
	}
	w.exec(`WITH x AS (INSERT INTO players(guild_id,dayz_player_id,display_name) VALUES($1,'elsewhere','Else') RETURNING id) INSERT INTO player_links(guild_id,player_id,discord_user_id,status) SELECT $1,id,'u1','VERIFIED' FROM x`, elsewhere)
	list, err := w.a.RankRoles.Members(w.ctx, s, "")
	if err != nil || len(list) != 1 || list[0].Tier != ranked.Unranked {
		t.Fatalf("a rank crossed over: %+v %v", list, err)
	}
	// The rollout switch stops everything.
	w.exec(`DELETE FROM rank_role_settings WHERE guild_id=$1`, elsewhere)
	w.flags.rows = nil
	w.flagsChanged()
	w.earn(p, 5)
	w.sweep()
	w.want("switched off by the platform", "u1", rankRoleID(ranked.Rookie))
}

// The whole way without anybody asking: a kill, a link and an unlink each reach Discord by themselves.
func TestRankRolesReactToEventsPostgres(t *testing.T) {
	w := newRankRoleWorld(t)
	w.a.Ranked.OnChange(w.a.rankRoleServerChanged)
	links := repository.NewLinkRepository(w.a.DB.Pool)
	svc := linking.NewService(links, repository.NewActivityRepository(w.a.DB.Pool), repository.NewServerRepository(w.a.DB.Pool), links)
	svc.SetLinkObserver(w.a.rankRoleMemberChanged)
	p := w.linked("u1")
	ctx, cancel := context.WithCancel(w.ctx)
	done := make(chan struct{})
	go func() { defer close(done); w.a.runRankRoles(ctx) }()
	defer func() { cancel(); <-done }()
	soon := func(what, role string) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			got := w.d.held("u1")
			if (role == "" && len(got) == 0) || (role != "" && slices.Equal(got, []string{role})) {
				return
			}
		}
		t.Fatalf("%s never reached Discord: %v", what, w.d.held("u1"))
	}
	time.Sleep(300 * time.Millisecond) // the first pass, which learns which servers to listen to
	w.earn(p, 1)
	soon("the first kill", rankRoleID(ranked.Rookie))
	w.earn(p, 2)
	soon("a promotion", rankRoleID(ranked.Bronze))
	if err := svc.Unlink(ctx, w.guildID, "u1"); err != nil {
		t.Fatal(err)
	}
	soon("the unlink", "")
}

func TestRankRolesAPIPostgres(t *testing.T) {
	w := newRankRoleWorld(t)
	w.a.saasAdminActionLimiter, w.a.saasAdminReadLimiter = newSaaSRateLimiter(time.Minute, 1000), newSaaSRateLimiter(time.Minute, 1000)
	w.exec(`DELETE FROM rank_role_settings WHERE guild_id=$1`, w.guildID)
	w.exec(`DELETE FROM rank_role_tiers WHERE guild_id=$1`, w.guildID)
	owner := w.f.OwnerDiscordID
	get := func() rankRoleView {
		t.Helper()
		rr := w.call(w.a.handleRankRoles, http.MethodGet, w.path("/ranked/roles"), owner, nil, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("read: %d %s", rr.Code, rr.Body)
		}
		return decodeBody[rankRoleView](t, rr)
	}
	body := func(v rankRoleView, on bool) map[string]any {
		tiers := []map[string]any{}
		for _, x := range v.Tiers {
			tiers = append(tiers, map[string]any{"tier": x.Tier, "roleId": x.RoleID, "color": x.Color, "icon": x.Icon})
		}
		return map[string]any{"enabled": on, "tiers": tiers}
	}
	save := func(b any, want int, says string) {
		t.Helper()
		rr := w.call(w.a.handleSaveRankRoles, http.MethodPut, w.path("/ranked/roles"), owner, b, nil)
		if rr.Code != want || !strings.Contains(rr.Body.String(), says) {
			t.Fatalf("save: %d %s", rr.Code, rr.Body)
		}
	}
	v := get()
	if v.Enabled || !v.Available || !v.Season || !v.Discord || len(v.Tiers) != 7 || v.Icons {
		t.Fatalf("a new server: %+v", v)
	}
	for _, r := range v.Roles {
		if slices.Contains([]string{rrStaff, rrBooster, onbLinked, "botrole"}, r.ID) {
			t.Fatalf("offered %s as a rank", r.Name)
		}
	}
	save(body(v, true), http.StatusBadRequest, "all seven ranks")

	// Making the roles: no permissions, the right order, no icon where the server can't have one.
	publish := func(create, look bool) rankRolePublish {
		t.Helper()
		rr := w.call(w.a.handlePublishRankRoles, http.MethodPost, w.path("/ranked/roles/publish"), owner, map[string]bool{"create": create, "look": look}, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("publish: %d %s", rr.Code, rr.Body)
		}
		return decodeBody[rankRolePublish](t, rr)
	}
	w.d.f.roles = append(w.d.f.roles, &discordgo.Role{ID: "600000000000000088", Name: "gold", Position: 8})
	got := publish(true, false)
	if !slices.Equal(got.Created, []string{"Rookie", "Bronze", "Silver", "Platinum", "Diamond", "Master"}) || !slices.Equal(got.Existing, []string{"Gold"}) || len(got.Problems) != 0 || got.Icons || len(w.d.icons) != 0 {
		t.Fatalf("created: %+v", got)
	}
	if again := publish(true, false); len(again.Created) != 0 {
		t.Fatalf("made twice: %+v", again)
	}
	v = get()
	last := 0
	for i := range v.Tiers {
		if v.Tiers[i].Tier == "GOLD" {
			v.Tiers[i].RoleID = "600000000000000088"
			continue
		}
		r := w.d.role(v.Tiers[i].RoleID)
		if r == nil || r.Permissions != 0 || r.Position <= last || r.Color != v.Tiers[i].DefaultColor {
			t.Fatalf("%s role: %+v", v.Tiers[i].Tier, r)
		}
		last = r.Position
	}
	if v.Enabled {
		t.Fatal("making the roles switched them on")
	}

	// Roles that may not be ranks.
	for role, says := range map[string]string{rrStaff: "staff permissions", onbLinked: "marks linked accounts", "123": "exist", v.Tiers[0].RoleID: "role of its own"} {
		bad := body(v, true)
		bad["tiers"].([]map[string]any)[6]["roleId"] = role
		save(bad, http.StatusBadRequest, says)
	}
	w.exec(`INSERT INTO factions(guild_id,name,tag,owner_player_id,discord_role_id) VALUES($1,'Wolves','WLV',$2,$3)`, w.guildID, w.killer, rrFaction)
	bad := body(v, true)
	bad["tiers"].([]map[string]any)[6]["roleId"] = rrFaction
	save(bad, http.StatusBadRequest, "belongs to a faction")

	// The preview says what will happen and does nothing.
	save(body(v, false), http.StatusOK, `"enabled":false`)
	p := w.linked("u1", v.Tiers[4].RoleID)
	w.earn(p, 3)
	writes := w.d.f.writes
	rr := w.call(w.a.handlePreviewRankRoles, http.MethodGet, w.path("/ranked/roles/preview"), owner, nil, nil)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"gets":"Bronze","loses":["Platinum"]`) || w.d.f.writes != writes {
		t.Fatalf("preview: %d %s", rr.Code, rr.Body)
	}
	save(body(v, true), http.StatusOK, `"enabled":true`)
	w.pass()
	w.want("switched on", "u1", v.Tiers[1].RoleID)
	if v = get(); v.Synced != 1 || v.Failed != 0 || v.ComparedAt == nil {
		t.Fatalf("counts: %+v", v)
	}

	// Icons and colours, once the server may have them. Only the look changes.
	w.d.features = []discordgo.GuildFeature{discordgo.GuildFeatureRoleIcons}
	var pic bytes.Buffer
	_ = png.Encode(&pic, image.NewNRGBA(image.Rect(0, 0, 300, 200)))
	icon := func(tier string, data []byte) int {
		return w.call(w.a.handleRankRoleIcon, http.MethodPut, w.path("/ranked/roles/icon"), owner, map[string]any{"tier": tier, "image": data}, nil).Code
	}
	if icon("GOLD", []byte("not a picture")) != http.StatusBadRequest || icon("UNRANKED", pic.Bytes()) != http.StatusBadRequest || icon("GOLD", pic.Bytes()) != http.StatusOK {
		t.Fatal("icon upload")
	}
	v = get()
	red := 0xFF0000
	v.Tiers[0].Color, v.Tiers[1].Icon = &red, rankroles.IconNone
	save(body(v, true), http.StatusOK, "")
	if got = publish(false, true); got.Updated != 7 || !got.Icons || len(got.Problems) != 0 {
		t.Fatalf("look: %+v", got)
	}
	if w.d.role(v.Tiers[0].RoleID).Color != red || w.d.icons[v.Tiers[3].RoleID] != v.Tiers[3].CustomIcon || w.d.icons[v.Tiers[1].RoleID] != "" || !strings.HasPrefix(w.d.icons[v.Tiers[6].RoleID], "data:image/png;base64,") {
		t.Fatal("the look did not reach Discord")
	}

	// Errors are shown with the player, and a resync tries again at once.
	w.d.fail = func(op string) error {
		if op == "add" {
			return &discordgo.RESTError{Message: &discordgo.APIErrorMessage{Code: discordgo.ErrCodeMissingPermissions}}
		}
		return nil
	}
	w.earn(p, 3)
	w.pass()
	if v = get(); v.Failed != 1 || len(v.Errors) != 1 || v.Errors[0].Player != "u1" || !strings.Contains(v.Errors[0].Message, "Manage Roles") {
		t.Fatalf("errors: %+v", v)
	}
	w.d.fail = nil
	if rr := w.call(w.a.handleResyncRankRoles, http.MethodPost, w.path("/ranked/roles/resync"), owner, nil, nil); rr.Code != http.StatusOK {
		t.Fatalf("resync: %d %s", rr.Code, rr.Body)
	}
	w.pass()
	w.want("resync", "u1", v.Tiers[2].RoleID)

	// Discord down: the page still opens and switching off still works.
	w.d.f.down = errors.New("down")
	if v = get(); v.Discord || !v.Enabled {
		t.Fatalf("Discord down: %+v", v)
	}
	save(body(v, true), http.StatusServiceUnavailable, "nothing was changed")
	save(body(v, false), http.StatusOK, `"enabled":false`)
	w.d.f.down = nil

	// Who may.
	stranger := syncUser(t, w.a, fmt.Sprintf("rr-stranger-%d", time.Now().UnixNano()), "Stranger").DiscordUserID
	for name, call := range map[string]func() int{
		"read": func() int {
			return w.call(w.a.handleRankRoles, http.MethodGet, w.path("/ranked/roles"), stranger, nil, nil).Code
		},
		"save": func() int {
			return w.call(w.a.handleSaveRankRoles, http.MethodPut, w.path("/ranked/roles"), stranger, body(v, false), nil).Code
		},
		"publish": func() int {
			return w.call(w.a.handlePublishRankRoles, http.MethodPost, w.path("/ranked/roles/publish"), stranger, map[string]bool{"create": true}, nil).Code
		},
		"icon": func() int {
			return w.call(w.a.handleRankRoleIcon, http.MethodPut, w.path("/ranked/roles/icon"), stranger, map[string]any{"tier": "GOLD"}, nil).Code
		},
		"resync": func() int {
			return w.call(w.a.handleResyncRankRoles, http.MethodPost, w.path("/ranked/roles/resync"), stranger, nil, nil).Code
		},
		"preview": func() int {
			return w.call(w.a.handlePreviewRankRoles, http.MethodGet, w.path("/ranked/roles/preview"), stranger, nil, nil).Code
		},
	} {
		if code := call(); code != http.StatusForbidden {
			t.Errorf("a stranger may %s: %d", name, code)
		}
	}
	// A second game server of this Discord server can't take over while the first is in use.
	save(body(v, true), http.StatusOK, "")
	first := w.serverID
	w.exec(`INSERT INTO game_servers(guild_id,provider,provider_service_id,game,platform,status,organization_id) VALUES($1,'NITRADO',$2,'dayz','PLAYSTATION','ACTIVE',$3)`, w.guildID, fmt.Sprintf("rr2-%d", time.Now().UnixNano()), w.f.OrgID)
	w.exec(`UPDATE rank_role_settings SET server_id=(SELECT MAX(id) FROM game_servers WHERE guild_id=$1) WHERE guild_id=$1`, w.guildID)
	save(body(v, true), http.StatusConflict, "another DayZ server")
	if v = get(); v.Enabled || v.OtherServer == "" {
		t.Fatalf("the other server's settings: %+v", v)
	}
	w.exec(`UPDATE rank_role_settings SET server_id=$2 WHERE guild_id=$1`, w.guildID, first)

	// Not rolled out: visible, but nothing can be changed.
	w.flags.rows = nil
	w.flagsChanged()
	save(body(v, false), http.StatusForbidden, "not available")
	if get().Available {
		t.Fatal("shown as available")
	}
	// Every change is in the audit log.
	var audits int
	if err := w.a.DB.Pool.QueryRow(w.ctx, `SELECT COUNT(DISTINCT action) FROM admin_audit_log WHERE installation_id=$1 AND action LIKE 'RANK_ROLES_%'`, w.f.InstallationID).Scan(&audits); err != nil || audits != 4 {
		t.Fatalf("audit actions: %d %v", audits, err)
	}
}
