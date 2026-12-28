//go:build integration

package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/featureflags"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// fakeBanList is Nitrado's ban list with the ways it can fail.
type fakeBanList struct {
	names      []string
	down       bool // every call fails
	addErrs    bool // the name is added, but the call reports an error
	ignoreAdd  bool // the call succeeds, the list does not change
	writes     int
	beforeAdd  func()
	afterTakes func()
}

var errFakeNitrado = errors.New("nitrado is unavailable")

func (f *fakeBanList) Banlist(context.Context, string) ([]string, error) {
	if f.down {
		return nil, errFakeNitrado
	}
	return append([]string(nil), f.names...), nil
}

func (f *fakeBanList) BanlistAdd(_ context.Context, _, name string) error {
	if f.beforeAdd != nil {
		f.beforeAdd()
	}
	if f.down {
		return errFakeNitrado
	}
	f.writes++
	if !f.ignoreAdd && !nameOn(f.names, name) {
		f.names = append(f.names, name)
	}
	if f.addErrs {
		return errFakeNitrado
	}
	return nil
}

func (f *fakeBanList) BanlistRemove(_ context.Context, _, name string) error {
	if f.down {
		return errFakeNitrado
	}
	f.writes++
	kept := f.names[:0:0]
	for _, n := range f.names {
		if !strings.EqualFold(n, name) {
			kept = append(kept, n)
		}
	}
	f.names = kept
	if f.afterTakes != nil {
		f.afterTakes()
	}
	return nil
}

type linkWorld struct {
	*clientAdminWorld
	l     *linkEnforcement
	list  *fakeBanList
	clock time.Time
	ran   int // minutes played, for the 5-minute rhythm of the player list
	posts []string
}

func newLinkWorld(t *testing.T, mode string) *linkWorld {
	w := &linkWorld{clientAdminWorld: newClientAdminWorld(t), list: &fakeBanList{}, clock: time.Now().UTC().Truncate(time.Second)}
	// The worker looks after every server in the database: none may be left from another test.
	w.exec(`DELETE FROM link_enforcement_bans`)
	w.exec(`DELETE FROM link_enforcement_settings`)
	w.setFlag(true)
	w.boot()
	if mode != "" {
		s := linkEnforcementDefaults(w.serverID, w.f.InstallationID)
		s.Mode, s.InviteURL = mode, "https://discord.gg/vendettaz"
		if err := w.l.store.SaveSettings(context.Background(), *s, "owner"); err != nil {
			t.Fatal(err)
		}
		w.l.refresh(context.Background())
	}
	return w
}

func (w *linkWorld) setFlag(on bool) {
	w.a.FeatureFlags = featureflags.New(&memFlagStore{rows: []featureflags.Override{{InstallationID: w.f.InstallationID, Flag: featureflags.LinkEnforcement, Enabled: on}}}, 0)
	if err := w.a.FeatureFlags.Refresh(context.Background()); err != nil {
		w.t.Fatal(err)
	}
}

// boot builds the worker anew, as a restarted bot would: nothing survives but the database.
func (w *linkWorld) boot() {
	w.l = &linkEnforcement{a: w.a, store: repository.NewLinkEnforcementRepository(w.a.DB.Pool), now: func() time.Time { return w.clock },
		lists: func(context.Context, int64) (linkBanList, string, error) { return w.list, w.providerServiceID, nil },
		send: func(_ context.Context, _, _ int64, m *discordgo.MessageSend) bool {
			text := m.Embeds[0].Title + "|" + m.Embeds[0].Description
			for _, f := range m.Embeds[0].Fields {
				text += "|" + f.Name + "=" + f.Value
			}
			w.posts = append(w.posts, text)
			return true
		}}
	w.a.LinkEnforcement = w.l
	w.l.refresh(context.Background())
}

func (w *linkWorld) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.a.DB.Pool.Exec(context.Background(), sql, args...); err != nil {
		w.t.Fatal(err)
	}
}

type linkTestPlayer struct {
	id   int64
	dayz string
	name string
}

func (w *linkWorld) player(name string) linkTestPlayer {
	p := linkTestPlayer{id: w.seedPlayer(name), name: name}
	if err := w.a.DB.Pool.QueryRow(context.Background(), `SELECT dayz_player_id FROM players WHERE id=$1`, p.id).Scan(&p.dayz); err != nil {
		w.t.Fatal(err)
	}
	return p
}

func (w *linkWorld) link(p linkTestPlayer) {
	w.t.Helper()
	w.exec(`INSERT INTO player_links(guild_id,player_id,discord_user_id,status,requested_username,verified_at) VALUES($1,$2,$3,'VERIFIED',$4,NOW())`, w.guildID, p.id, fmt.Sprintf("d-%d", p.id), p.name)
}

func (w *linkWorld) sight(kind killfeed.SightingKind, players ...linkTestPlayer) {
	ids := []string{}
	for _, p := range players {
		ids = append(ids, p.dayz)
	}
	linkTimeRecorder{a: w.a, guildID: w.guildID, serverID: w.serverID}.ObservePresence(killfeed.PresenceSighting{Kind: kind, PlayerIDs: ids, At: w.clock})
}

// play lets minutes pass with the players online: a player list every 5 minutes and a worker pass.
func (w *linkWorld) play(minutes int, players ...linkTestPlayer) {
	for i := 0; i < minutes; i++ {
		w.clock = w.clock.Add(time.Minute)
		if w.ran++; w.ran%5 == 0 {
			w.sight(killfeed.SightingListed, players...)
		}
		w.l.tick(context.Background())
	}
}

func (w *linkWorld) wait(minutes int) { w.play(minutes) }

// join also aligns the player lists with the join, so minutes are proven exactly on the fives. On a
// real server the list comes up to 5 minutes after the player's 60th minute, never before it.
func (w *linkWorld) join(p linkTestPlayer) {
	w.ran = 0
	w.sight(killfeed.SightingJoined, p)
}
func (w *linkWorld) leave(p linkTestPlayer) { w.sight(killfeed.SightingLeft, p) }

func (w *linkWorld) minutes(p linkTestPlayer) int64 {
	w.t.Helper()
	var n int64
	if err := w.a.DB.Pool.QueryRow(context.Background(), `SELECT counted_seconds/60 FROM link_enforcement_players WHERE server_id=$1 AND player_id=$2`, w.serverID, p.id).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

// bans is the player's history, oldest first: STATUS or STATUS:OUTCOME.
func (w *linkWorld) bans(p linkTestPlayer) string {
	w.t.Helper()
	var out string
	if err := w.a.DB.Pool.QueryRow(context.Background(), `SELECT COALESCE(string_agg(status || CASE WHEN outcome<>'' THEN ':'||outcome ELSE '' END, ' ' ORDER BY id),'') FROM link_enforcement_bans WHERE player_id=$1`, p.id).Scan(&out); err != nil {
		w.t.Fatal(err)
	}
	return out
}

func (w *linkWorld) want(p linkTestPlayer, bans string, listed bool) {
	w.t.Helper()
	if got := w.bans(p); got != bans || nameOn(w.list.names, p.name) != listed {
		w.t.Fatalf("bans %q, on the list %v; want %q, %v (list %v)", got, nameOn(w.list.names, p.name), bans, listed, w.list.names)
	}
}

func (w *linkWorld) posted(part string) int {
	n := 0
	for _, p := range w.posts {
		if strings.Contains(p, part) {
			n++
		}
	}
	return n
}

// Case 1.
func TestLinkEnforcementNeverTouchesALinkedPlayer(t *testing.T) {
	w := newLinkWorld(t, "ENFORCE")
	p := w.player("Linked_One")
	w.link(p)
	w.join(p)
	w.play(180, p)
	w.want(p, "", false)
	if w.minutes(p) != 0 || w.list.writes != 0 || len(w.posts) != 0 {
		t.Fatalf("minutes %d, writes %d, posts %v", w.minutes(p), w.list.writes, w.posts)
	}
}

// Cases 2, 6 and 7: joins unlinked, is banned at 60 minutes and not before, free 30 minutes later.
// Then the approved repeat rule: 10 more minutes, another ban, the total never reset.
func TestLinkEnforcementBansAtSixtyMinutesAndLiftsAfterThirty(t *testing.T) {
	w := newLinkWorld(t, "ENFORCE")
	p := w.player("Late_Linker")
	w.join(p)
	w.play(59, p)
	w.want(p, "", false)
	w.play(1, p)
	w.want(p, "ACTIVE", true)
	if w.posted("Temporary ban: account not linked") != 1 || w.posted("Gameplay time=60 min") != 1 || w.posted("Ban length=30 min") != 1 || w.posted("Ends=<t:") != 1 || w.posted("Account=Not linked") != 1 {
		t.Fatalf("posts %v", w.posts)
	}
	w.leave(p)
	w.wait(29)
	w.want(p, "ACTIVE", true)
	w.wait(1)
	w.want(p, "ENDED:EXPIRED", false)
	if w.posted("Temporary ban ended") != 1 {
		t.Fatalf("posts %v", w.posts)
	}
	w.join(p)
	w.play(9, p)
	w.want(p, "ENDED:EXPIRED", false)
	w.play(1, p)
	w.want(p, "ENDED:EXPIRED ACTIVE", true)
	if w.minutes(p) != 70 {
		t.Fatalf("the total was reset: %d", w.minutes(p))
	}
}

// Case 3.
func TestLinkEnforcementKeepsTimeOverAReconnect(t *testing.T) {
	w := newLinkWorld(t, "ENFORCE")
	p := w.player("Comes_Back")
	w.join(p)
	w.play(30, p)
	w.leave(p)
	w.wait(240)
	if w.minutes(p) != 30 {
		t.Fatalf("time offline was counted: %d", w.minutes(p))
	}
	w.join(p)
	w.play(25, p)
	w.want(p, "", false)
	w.play(5, p)
	w.want(p, "ACTIVE", true)
}

// Case 4: a death and a new character are not sightings; a respawn may log a new connect line.
func TestLinkEnforcementKeepsTimeOverADeath(t *testing.T) {
	w := newLinkWorld(t, "ENFORCE")
	p := w.player("Dies_Often")
	w.join(p)
	w.play(40, p)
	w.exec(`INSERT INTO deaths(guild_id,session_id,event_fingerprint,player_id,death_type) VALUES($1,'s',$2,$3,'DIED')`, w.guildID, fmt.Sprintf("le-%d", p.id), p.id)
	w.join(p)
	w.play(20, p)
	w.want(p, "ACTIVE", true)
	if w.minutes(p) != 60 {
		t.Fatalf("minutes %d", w.minutes(p))
	}
}

// Case 5.
func TestLinkEnforcementLinkingAtFiftyNineMinutes(t *testing.T) {
	w := newLinkWorld(t, "ENFORCE")
	p := w.player("Just_In_Time")
	w.join(p)
	w.play(59, p)
	w.link(p)
	w.play(60, p)
	w.want(p, "", false)
	if w.list.writes != 0 {
		t.Fatal("the list was written")
	}
	// Unlinking later gives a new hour, once.
	w.exec(`UPDATE player_links SET status='UNLINKED' WHERE player_id=$1`, p.id)
	w.play(50, p)
	w.want(p, "", false)
	w.play(15, p)
	w.want(p, "ACTIVE", true)
}

// Case 8, and linking at the very moment the ban is being placed.
func TestLinkEnforcementLinkingEndsTheBan(t *testing.T) {
	w := newLinkWorld(t, "ENFORCE")
	p := w.player("Links_While_Banned")
	w.join(p)
	w.play(60, p)
	w.want(p, "ACTIVE", true)
	w.link(p)
	w.wait(1)
	w.want(p, "ENDED:LINKED", false)

	q := w.player("Links_During_Write")
	w.join(q)
	w.list.beforeAdd = func() { w.list.beforeAdd = nil; w.link(q) }
	w.play(60, q)
	w.want(q, "ENDED:LINKED", false)
}

// Case 9: server and bot restarts, in the grace period and during a ban.
func TestLinkEnforcementSurvivesRestarts(t *testing.T) {
	w := newLinkWorld(t, "ENFORCE")
	p := w.player("Restarted")
	w.join(p)
	w.play(30, p)
	w.boot()
	w.clock = w.clock.Add(8 * time.Minute) // the server restarts: down, then players join again
	w.join(p)
	if w.minutes(p) != 30 {
		t.Fatalf("minutes %d", w.minutes(p))
	}
	w.play(30, p)
	w.want(p, "ACTIVE", true)
	w.leave(p)
	w.clock = w.clock.Add(3 * time.Hour) // the bot is down when the ban should end
	w.boot()
	w.l.tick(context.Background())
	w.want(p, "ENDED:EXPIRED", false)
}

// A bot that stopped between the write and its record must recognise its own ban.
func TestLinkEnforcementRecoversAWriteItNeverRecorded(t *testing.T) {
	w := newLinkWorld(t, "ENFORCE")
	p := w.player("Half_Written")
	w.join(p)
	w.list.addErrs = true // written, but reported as failed
	w.play(60, p)
	w.want(p, "PENDING", true)
	w.list.addErrs = false
	w.boot()
	w.play(2, p)
	w.want(p, "ACTIVE", true)
	w.leave(p)
	w.wait(31)
	w.want(p, "ENDED:EXPIRED", false)

	// The same, but the player links before the recovery: the name must come off.
	q := w.player("Half_Written_Two")
	w.join(q)
	w.list.addErrs = true
	w.play(60, q)
	w.want(q, "PENDING", true)
	w.link(q)
	w.list.addErrs = false
	w.play(5, q)
	w.want(q, "CANCELLED:LINKED", false)
}

// Case 10.
func TestLinkEnforcementWhenNitradoIsUnavailable(t *testing.T) {
	w := newLinkWorld(t, "ENFORCE")
	p := w.player("Outage")
	w.join(p)
	w.list.down = true
	w.play(70, p)
	w.want(p, "PENDING", false)
	if w.posted("Temporary ban: account not linked") != 0 || w.posted("could not be placed yet") != 1 || w.posted("**not** known to be banned") != 1 {
		t.Fatalf("a ban was reported that did not happen, or the failure was not: %v", w.posts)
	}
	w.list.down = false
	w.play(5, p)
	w.want(p, "ACTIVE", true)
	w.leave(p)
	w.list.down = true
	w.wait(60) // the ban is over, but Nitrado is not reachable
	w.want(p, "ACTIVE", true)
	if w.posted("could not be lifted yet") != 1 || w.posted("Temporary ban ended") != 0 {
		t.Fatalf("posts %v", w.posts)
	}
	w.list.down = false
	w.wait(6)
	w.want(p, "ENDED:EXPIRED", false)

	// Nitrado accepts the change and does not make it: never a success.
	q := w.player("Silent_Refusal")
	w.join(q)
	w.list.ignoreAdd = true
	w.play(60, q)
	w.want(q, "PENDING", false)
	w.play(75, q)
	if !strings.Contains(w.bans(q), "FAILED:NITRADO") || w.posted("The ban failed") == 0 {
		t.Fatalf("bans %q posts %v", w.bans(q), w.posts)
	}
}

// Case 11: the same lines again, late lines, and a log that has stopped.
func TestLinkEnforcementIgnoresRepeatedAndStaleEvidence(t *testing.T) {
	w := newLinkWorld(t, "ENFORCE")
	p := w.player("Echo")
	w.join(p)
	start := w.clock
	w.play(30, p)
	end := w.clock
	for i := 0; i < 3; i++ { // the log is read again from its start
		for w.clock = start; !w.clock.After(end); w.clock = w.clock.Add(5 * time.Minute) {
			w.join(p)
			w.sight(killfeed.SightingListed, p)
		}
	}
	w.clock = end
	if w.minutes(p) != 30 {
		t.Fatalf("minutes %d", w.minutes(p))
	}
	// A gap in the log is not playing time.
	w.clock = w.clock.Add(40 * time.Minute)
	w.sight(killfeed.SightingListed, p)
	if w.minutes(p) != 30 {
		t.Fatalf("minutes over the gap %d", w.minutes(p))
	}
	// 60 minutes are proven, but by lines that arrive half an hour late: nobody is banned on them.
	for i := 0; i < 6; i++ {
		w.clock = w.clock.Add(5 * time.Minute)
		w.sight(killfeed.SightingListed, p)
	}
	w.clock = w.clock.Add(31 * time.Minute)
	w.l.tick(context.Background())
	if w.minutes(p) != 60 {
		t.Fatalf("minutes %d", w.minutes(p))
	}
	w.want(p, "", false)
	w.sight(killfeed.SightingListed, p) // the log is current again
	w.l.tick(context.Background())
	w.l.tick(context.Background())
	w.want(p, "ACTIVE", true)
	if w.list.writes != 1 {
		t.Fatalf("%d writes", w.list.writes)
	}
}

// Case 12.
func TestLinkEnforcementLeavesStaffBansAlone(t *testing.T) {
	ctx := context.Background()
	w := newLinkWorld(t, "ENFORCE")
	w.list.names = []string{"OldCheater", "already_banned"}
	p := w.player("Already_Banned")
	w.join(p)
	w.play(60, p)
	w.want(p, "SKIPPED:ALREADY_BANNED", true)
	if w.list.writes != 0 {
		t.Fatal("a staff ban was written over")
	}
	// Staff ban the player during ours: the name stays when ours ends.
	q := w.player("Banned_Twice")
	w.join(q)
	w.play(60, q)
	w.want(q, "ACTIVE", true)
	if _, err := w.a.ClientAdmin.AddAccessEntry(ctx, w.f.InstallationID, "BANLIST", "banned_twice", "cheating", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	w.leave(q)
	w.wait(31)
	w.want(q, "ENDED:KEPT_FOR_STAFF", true)
	// Staff ban the player in the instant ours is lifted: their name is put back.
	r := w.player("Banned_Mid_Lift")
	w.join(r)
	w.play(60, r)
	w.want(r, "ACTIVE", true)
	w.list.afterTakes = func() {
		w.list.afterTakes = nil
		if _, err := w.a.ClientAdmin.AddAccessEntry(ctx, w.f.InstallationID, "BANLIST", r.name, "cheating", "", nil, nil); err != nil {
			t.Error(err)
		}
	}
	w.leave(r)
	w.wait(31)
	w.want(r, "ENDED:KEPT_FOR_STAFF", true)
	if !nameOn(w.list.names, "OldCheater") {
		t.Fatal("an unrelated ban is gone")
	}
}

// Case 13: two clients with different settings, served by the one worker the bot has.
func TestLinkEnforcementKeepsServersApart(t *testing.T) {
	ctx := context.Background()
	a := newLinkWorld(t, "ENFORCE")
	b := &linkWorld{clientAdminWorld: newClientAdminWorld(t), list: &fakeBanList{}}
	s := linkEnforcementDefaults(b.serverID, b.f.InstallationID)
	s.Mode, s.InviteURL, s.GraceMinutes, s.BanMinutes = "ENFORCE", "https://discord.gg/other", 20, 15
	if err := a.l.store.SaveSettings(ctx, *s, "owner"); err != nil {
		t.Fatal(err)
	}
	a.a.FeatureFlags = featureflags.New(&memFlagStore{rows: []featureflags.Override{
		{InstallationID: a.f.InstallationID, Flag: featureflags.LinkEnforcement, Enabled: true}, {InstallationID: b.f.InstallationID, Flag: featureflags.LinkEnforcement, Enabled: true}}}, 0)
	if err := a.a.FeatureFlags.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	lists := map[int64]*fakeBanList{a.serverID: a.list, b.serverID: b.list}
	a.l.lists = func(_ context.Context, server int64) (linkBanList, string, error) { return lists[server], "", nil }
	a.l.refresh(ctx)
	b.a, b.l = a.a, a.l
	pa, pb := a.player("Same_Name"), b.player("Same_Name")
	online := map[*linkWorld][]linkTestPlayer{a: {pa}, b: {pb}}
	run := func(minutes int) {
		for i := 0; i < minutes; i++ {
			a.clock = a.clock.Add(time.Minute)
			b.clock = a.clock
			if a.ran++; a.ran%5 == 0 {
				a.sight(killfeed.SightingListed, online[a]...)
				b.sight(killfeed.SightingListed, online[b]...)
			}
			a.l.tick(ctx)
		}
	}
	b.clock = a.clock
	a.join(pa)
	b.join(pb)
	run(20)
	a.want(pa, "", false)
	b.want(pb, "ACTIVE", true)
	online[b] = nil
	run(14)
	b.want(pb, "ACTIVE", true)
	run(1)
	b.want(pb, "ENDED:EXPIRED", false)
	run(24)
	a.want(pa, "", false)
	run(1)
	a.want(pa, "ACTIVE", true)
	b.want(pb, "ENDED:EXPIRED", false)
	online[a] = nil
	run(29)
	a.want(pa, "ACTIVE", true)
	run(1)
	a.want(pa, "ENDED:EXPIRED", false)
}

func TestLinkEnforcementHoldsBackWhenItCannotBeSure(t *testing.T) {
	w := newLinkWorld(t, "ENFORCE")
	// Two players with one name: a ban by name could hit either.
	p, twin := w.player("Twins"), w.player("twins")
	w.join(p)
	w.join(twin)
	w.play(60, p, twin)
	if w.list.writes != 0 || !strings.Contains(w.bans(p), "SKIPPED:NAME_UNCLEAR") {
		t.Fatalf("bans %q writes %d", w.bans(p), w.list.writes)
	}
	// An open link request holds the ban, and staff are reminded after a day.
	q := w.player("Asked_Staff")
	w.exec(`INSERT INTO identity_reviews(guild_id,server_id,discord_user_id,player_id,platform,kind,created_at) VALUES($1,$2,$3,$4,'PLAYSTATION','VERIFY',$5)`, w.guildID, w.serverID, fmt.Sprintf("d-%d", q.id), q.id, w.clock.Add(-25*time.Hour))
	w.join(q)
	w.play(90, q)
	w.want(q, "", false)
	if w.posted("Link requests are waiting") != 1 {
		t.Fatalf("posts %v", w.posts)
	}
	w.exec(`UPDATE identity_reviews SET status='DENIED' WHERE player_id=$1`, q.id)
	w.play(5, q)
	w.want(q, "ACTIVE", true)
	// Still listed as playing: the game server did not act on the ban, and staff are told once.
	w.play(20, q)
	if w.posted("still playing") != 1 {
		t.Fatalf("posts %v", w.posts)
	}
}

func TestLinkEnforcementSwitchingOffLiftsEveryBan(t *testing.T) {
	w := newLinkWorld(t, "ENFORCE")
	p := w.player("Freed_By_Mode")
	w.join(p)
	w.play(60, p)
	w.want(p, "ACTIVE", true)
	s, _ := w.l.store.Settings(context.Background(), w.serverID)
	s.Mode = "OFF"
	if err := w.l.store.SaveSettings(context.Background(), *s, ""); err != nil {
		t.Fatal(err)
	}
	w.wait(1)
	w.want(p, "ENDED:SWITCHED_OFF", false)

	s.Mode = "ENFORCE"
	if err := w.l.store.SaveSettings(context.Background(), *s, ""); err != nil {
		t.Fatal(err)
	}
	w.l.refresh(context.Background())
	q := w.player("Freed_By_Flag")
	w.join(q)
	w.play(60, q)
	w.want(q, "ACTIVE", true)
	w.setFlag(false)
	w.wait(1)
	w.want(q, "ENDED:SWITCHED_OFF", false)
	before := w.minutes(q)
	w.l.refresh(context.Background())
	w.join(q)
	w.play(60, q)
	if w.minutes(q) != before {
		t.Fatal("time was counted while the feature is off")
	}
}

func TestLinkEnforcementAPI(t *testing.T) {
	w := newLinkWorld(t, "")
	path := w.path("/link-enforcement")
	get := func() linkEnforcementDTO {
		t.Helper()
		rr := w.call(w.a.handleGetLinkEnforcement, http.MethodGet, path, w.f.OwnerDiscordID, nil, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("%d %s", rr.Code, rr.Body)
		}
		return decodeBody[linkEnforcementDTO](t, rr)
	}
	put := func(s linkEnforcementSettingsDTO) int {
		return w.call(w.a.handleSetLinkEnforcement, http.MethodPut, path, w.f.OwnerDiscordID, s, nil).Code
	}
	d := get()
	if d.Settings.Mode != "OFF" || d.Settings.GraceMinutes != 60 || d.Settings.BanMinutes != 30 || !d.Available || d.LogFresh {
		t.Fatalf("defaults %+v", d)
	}
	s := d.Settings
	s.Mode = "WATCH"
	if put(s) == http.StatusOK {
		t.Fatal("running without an invite")
	}
	s.InviteURL = "https://evil.example/x"
	if put(s) == http.StatusOK {
		t.Fatal("an address that is no Discord invite")
	}
	s.InviteURL = "discord.gg/vendettaz"
	if put(s) != http.StatusOK {
		t.Fatal("watch mode refused")
	}
	d = get()
	if d.Settings.InviteURL != "https://discord.gg/vendettaz" || !strings.Contains(d.Settings.BanReason, "Join discord.gg/vendettaz and link") {
		t.Fatalf("settings %+v", d.Settings)
	}
	s = d.Settings
	s.Mode = "ENFORCE"
	if put(s) == http.StatusOK {
		t.Fatal("enforcing without the ban check")
	}
	s.BanChecked = true
	if put(s) != http.StatusOK {
		t.Fatal("enforcing refused after the check")
	}
	s.BanChecked, s.GraceMinutes = false, 45 // the confirmation is kept
	if put(s) != http.StatusOK || !get().Settings.BanChecked {
		t.Fatal("the ban check was lost")
	}
	s.GraceMinutes = 1
	if put(s) == http.StatusOK {
		t.Fatal("one minute of grace")
	}
	stranger := syncUser(t, w.a, fmt.Sprintf("le-stranger-%d", time.Now().UnixNano()), "Stranger")
	if rr := w.call(w.a.handleGetLinkEnforcement, http.MethodGet, path, stranger.DiscordUserID, nil, nil); rr.Code != http.StatusForbidden {
		t.Fatalf("stranger: %d", rr.Code)
	}

	p := w.player("Manual_Case")
	w.join(p)
	w.play(5, p)
	act := func(action string) int {
		return w.call(w.a.handleLinkEnforcementPlayer, http.MethodPost, path+"/players/x/"+action, w.f.OwnerDiscordID, nil, map[string]string{"playerID": fmt.Sprint(p.id), "action": action}).Code
	}
	if act("ban") != http.StatusOK || act("ban") == http.StatusOK {
		t.Fatal("manual ban, or a second one on top")
	}
	w.wait(1)
	w.want(p, "ACTIVE", true)
	if act("lift") != http.StatusOK {
		t.Fatal("lift refused")
	}
	w.wait(1)
	w.want(p, "ENDED:BY_STAFF", false)
	if act("exempt") != http.StatusOK || act("ban") == http.StatusOK {
		t.Fatal("an exempt player was banned")
	}
	w.join(p)
	w.play(120, p)
	w.want(p, "ENDED:BY_STAFF", false)
	if act("unexempt") != http.StatusOK || act("reset") != http.StatusOK || w.minutes(p) != 0 {
		t.Fatal("unexempt or reset")
	}
	d = get()
	if len(d.Players) != 1 || len(d.History) != 1 || !d.LogFresh || !d.Players[0].Online {
		t.Fatalf("state %+v", d)
	}
}

// The same flow against the real Nitrado client and its HTTP calls (a local server, not Nitrado).
func TestLinkEnforcementWithTheNitradoClient(t *testing.T) {
	w := newLinkWorld(t, "ENFORCE")
	calls := withFakeNitradoActions(t, w.a)
	w.l.lists = func(context.Context, int64) (linkBanList, string, error) {
		return w.a.saasNitradoClientFactory("token"), w.providerServiceID, nil
	}
	p := w.player("Over_Http")
	w.join(p)
	w.play(60, p)
	if w.bans(p) != "ACTIVE" {
		t.Fatalf("bans %q", w.bans(p))
	}
	w.leave(p)
	w.wait(31)
	if w.bans(p) != "ENDED:EXPIRED" {
		t.Fatalf("bans %q", w.bans(p))
	}
	writes := 0
	for _, c := range *calls {
		if strings.HasPrefix(c, "POST") {
			writes++
			if c != "POST /services/"+w.providerServiceID+"/gameservers/settings" {
				t.Fatalf("call %s", c)
			}
		}
	}
	if writes != 2 || len(*calls) > 8 {
		t.Fatalf("%d writes in %d calls", writes, len(*calls))
	}
}
