//go:build integration

package app

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/featureflags"
	"github.com/yourname/dayz-killfeed/internal/onboarding"
	"github.com/yourname/dayz-killfeed/internal/presentation"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

const (
	onbMember = "500000000000000001"
	onbLinked = "500000000000000002"
	onbStaff  = "500000000000000003"
)

type fakeOnbDiscord struct {
	members map[string]*discordgo.Member
	roles   []*discordgo.Role
	down    error
	writes  int
}

func (f *fakeOnbDiscord) Member(_, u string) (*discordgo.Member, error) {
	if f.down != nil {
		return nil, f.down
	}
	if m := f.members[u]; m != nil {
		return &discordgo.Member{User: m.User, Roles: slices.Clone(m.Roles)}, nil
	}
	return nil, &discordgo.RESTError{Message: &discordgo.APIErrorMessage{Code: discordgo.ErrCodeUnknownMember}}
}
func (f *fakeOnbDiscord) Members(_, after string, _ int) ([]*discordgo.Member, error) {
	var out []*discordgo.Member
	for id, m := range f.members {
		if id > after {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].User.ID < out[j].User.ID })
	return out, f.down
}
func (f *fakeOnbDiscord) Roles(string) ([]*discordgo.Role, error) { return f.roles, f.down }
func (f *fakeOnbDiscord) AddRole(_, u, r string) error {
	f.writes++
	if f.down != nil {
		return f.down
	}
	f.members[u].Roles = append(f.members[u].Roles, r)
	return nil
}
func (f *fakeOnbDiscord) RemoveRole(_, u, r string) error {
	f.writes++
	if f.down != nil {
		return f.down
	}
	f.members[u].Roles = slices.DeleteFunc(f.members[u].Roles, func(x string) bool { return x == r })
	return nil
}
func (f *fakeOnbDiscord) BotID() string { return "bot" }
func (f *fakeOnbDiscord) join(u string, roles ...string) {
	f.members[u] = &discordgo.Member{User: &discordgo.User{ID: u}, Roles: roles}
}
func (f *fakeOnbDiscord) has(u, r string) bool { return slices.Contains(f.members[u].Roles, r) }

type onbSetup struct{ discord.SetupStore }

func (onbSetup) Get(g string) (*discord.GuildSetup, error) {
	return &discord.GuildSetup{GuildID: g, VerifiedRoleID: onbLinked}, nil
}

type onbWorld struct {
	*identityWorld
	d     *fakeOnbDiscord
	guild int64
	ctx   context.Context
}

func newOnbWorld(t *testing.T, mode string) *onbWorld {
	iw := newIdentityAppWorld(t)
	w := &onbWorld{identityWorld: iw, ctx: context.Background(), d: &fakeOnbDiscord{members: map[string]*discordgo.Member{}, roles: []*discordgo.Role{
		{ID: "botrole", Position: 50, Permissions: discordgo.PermissionAdministrator}, {ID: onbMember, Position: 5}, {ID: onbLinked, Position: 2}, {ID: onbStaff, Position: 9, Permissions: discordgo.PermissionBanMembers}}}}
	w.d.join("bot", "botrole")
	w.d.members["bot"].User.Bot = true
	iw.flags.rows = append(iw.flags.rows, featureflags.Override{InstallationID: iw.f.InstallationID, Flag: featureflags.MemberOnboarding, Enabled: true})
	if err := w.a.FeatureFlags.Refresh(w.ctx); err != nil {
		t.Fatal(err)
	}
	w.a.Onboarding, w.a.onboardingAPI, w.a.setupStore = repository.NewOnboardingRepository(w.a.DB.Pool), w.d, onbSetup{}
	if err := w.a.DB.Pool.QueryRow(w.ctx, `SELECT id FROM guilds WHERE discord_guild_id=$1`, iw.f.DiscordGuildID).Scan(&w.guild); err != nil {
		t.Fatal(err)
	}
	w.mode(mode)
	return w
}

func (w *onbWorld) mode(mode string) {
	w.t.Helper()
	if err := w.a.Onboarding.SaveSettings(w.ctx, onboarding.Settings{GuildRowID: w.guild, Mode: mode, MemberRoleID: onbMember}, "test"); err != nil {
		w.t.Fatal(err)
	}
}

func (w *onbWorld) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.a.DB.Pool.Exec(w.ctx, sql, args...); err != nil {
		w.t.Fatal(err)
	}
}

func (w *onbWorld) link(user string) {
	w.t.Helper()
	w.exec(`WITH p AS (INSERT INTO players(guild_id,dayz_player_id,display_name) VALUES($1,$2,$2) RETURNING id)
INSERT INTO player_links(guild_id,player_id,discord_user_id,status) SELECT $1,id,$3,'VERIFIED' FROM p`, w.guild, "dz-"+user, user)
}
func (w *onbWorld) unlink(user string) {
	w.exec(`UPDATE player_links SET status='UNLINKED' WHERE guild_id=$1 AND discord_user_id=$2`, w.guild, user)
}

func (w *onbWorld) tap(user, id string, values ...string) moduleReply {
	w.t.Helper()
	var got []moduleReply
	i := &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{GuildID: w.f.DiscordGuildID, Type: discordgo.InteractionMessageComponent, Member: &discordgo.Member{User: &discordgo.User{ID: user}},
		Data: discordgo.MessageComponentInteractionData{CustomID: onboardingPrefix + id, Values: values}}}
	w.a.answerOnboarding(i, func(kind string, d *discordgo.InteractionResponseData) { got = append(got, moduleReply{kind, d}) })
	if len(got) != 1 {
		w.t.Fatalf("%s: %d replies", id, len(got))
	}
	for _, e := range got[0].data.Embeds {
		if bad := presentation.CheckEmbed(e); len(bad) > 0 {
			w.t.Fatalf("%s breaks the design rules: %v", id, bad)
		}
	}
	if raw, _ := json.Marshal(got[0].data.Components); len(got[0].data.Components) > 5 {
		w.t.Fatalf("too many rows: %s", raw)
	}
	return got[0]
}

var onbAnswers = [][2]string{{"heard", "tiktok"}, {"platform", "ps5"}, {"style", "duo"}, {"interests", "pvp"}, {"experience", "casual"}}

func (w *onbWorld) steps(user string) {
	w.tap(user, "p:rules")
	w.tap(user, "p:verify")
	for _, a := range onbAnswers {
		w.tap(user, "u:answer:"+a[0], a[1])
	}
}

func TestOnboardingOpensOnlyWhenEverythingIsDonePostgres(t *testing.T) {
	w := newOnbWorld(t, onboarding.ModeOn)
	w.d.join("u1")
	closed := func(when string) {
		t.Helper()
		w.a.onboardingPass(w.ctx)
		if w.d.has("u1", onbMember) {
			t.Fatalf("the server opened %s", when)
		}
	}
	// Steps can't be skipped by pressing a later or an old button.
	w.tap("u1", "p:verify")
	w.tap("u1", "u:answer:heard", "tiktok")
	if m, _ := w.a.Onboarding.Member(w.ctx, w.guild, "u1"); m.ConfirmedAt != nil || len(m.Answers) != 0 {
		t.Fatalf("a step was skipped: %+v", m)
	}
	w.tap("u1", "p:rules")
	closed("after the rules")
	w.tap("u1", "p:verify")
	closed("after the Discord check")
	w.tap("u1", "u:answer:platform", "xbox")
	for _, a := range onbAnswers[:4] {
		w.tap("u1", "u:answer:"+a[0], a[1])
	}
	closed("with a question open")
	w.tap("u1", "u:answer:experience", "casual")
	closed("without a linked account")
	w.link("u1")
	w.a.onboardingPass(w.ctx)
	if !w.d.has("u1", onbMember) || !w.d.has("u1", onbLinked) {
		t.Fatalf("not let in after linking: %v", w.d.members["u1"].Roles)
	}
	if r := w.tap("u1", "p:start"); !strings.Contains(r.data.Embeds[0].Title, "You're in") {
		t.Fatal(r.data.Embeds[0].Title)
	}
	writes := w.d.writes
	w.a.onboardingPass(w.ctx)
	if w.d.writes != writes {
		t.Fatal("a settled member is written again")
	}

	// Leaving and coming back restores both roles, on the join and without it.
	w.d.join("u1")
	w.a.onboardingRejoined(w.ctx, w.f.DiscordGuildID, "u1")
	if !w.d.has("u1", onbMember) || !w.d.has("u1", onbLinked) {
		t.Fatal("a rejoin did not restore access")
	}
	w.d.join("u1")
	w.exec(`UPDATE onboarding_members SET checked_at=NOW()-INTERVAL '2 hours' WHERE discord_user_id='u1' AND guild_id=$1`, w.guild)
	w.a.onboardingPass(w.ctx)
	if !w.d.has("u1", onbMember) {
		t.Fatal("the hourly check did not restore access")
	}

	w.unlink("u1")
	w.a.onboardingPass(w.ctx)
	if w.d.has("u1", onbMember) {
		t.Fatal("unlinking kept the server open")
	}

	// Linking first works too: the last press lets the member in at once.
	w.d.join("u2")
	w.link("u2")
	w.steps("u2")
	if !w.d.has("u2", onbMember) {
		t.Fatal("not let in by the last answer")
	}
}

func TestOnboardingNeverLocksOutExistingMembersPostgres(t *testing.T) {
	w := newOnbWorld(t, onboarding.ModeOn)
	w.d.join("old", onbMember)
	w.d.join("oldlinked", onbMember, onbLinked)
	w.link("oldlinked")
	w.tap("old", "p:rules")
	w.a.onboardingPass(w.ctx)
	w.unlink("oldlinked")
	w.a.onboardingPass(w.ctx)
	if !w.d.has("old", onbMember) || !w.d.has("oldlinked", onbMember) || w.d.writes != 0 {
		t.Fatalf("existing members were touched (%d writes)", w.d.writes)
	}
	report := w.a.setupOnboarding(w.ctx, w.f.DiscordGuildID, "admin", "", "")
	if !strings.Contains(report, "keeps it):** 2") {
		t.Fatal(report)
	}
}

func TestOnboardingOutagesTakeNothingPostgres(t *testing.T) {
	w := newOnbWorld(t, onboarding.ModeOn)
	w.d.join("u1")
	w.link("u1")
	w.d.down = errors.New("discord is down")
	w.steps("u1")
	if r := w.tap("u1", "u:start"); !strings.Contains(r.data.Embeds[0].Title, "All steps finished") {
		t.Fatal(r.data.Embeds[0].Title)
	}
	w.d.down = nil
	w.exec(`UPDATE onboarding_members SET retry_at=NOW() WHERE guild_id=$1`, w.guild)
	w.a.onboardingPass(w.ctx)
	if !w.d.has("u1", onbMember) {
		t.Fatal("access did not follow after the outage")
	}

	// No database: the pass and a press do nothing at Discord.
	pool := w.a.Onboarding
	dead, cancel := context.WithCancel(w.ctx)
	cancel()
	writes := w.d.writes
	w.a.onboardingPass(dead)
	if w.a.Onboarding = pool; w.d.writes != writes || !w.d.has("u1", onbMember) {
		t.Fatal("a database outage changed a role")
	}

	// A member role that became a staff role is not given any more.
	w.d.roles[1].Permissions = discordgo.PermissionAdministrator
	w.d.join("u2")
	w.link("u2")
	w.steps("u2")
	if w.d.has("u2", onbMember) {
		t.Fatal("a role with staff permissions was given")
	}
}

func TestOnboardingOffAndWatchChangeNothingPostgres(t *testing.T) {
	w := newOnbWorld(t, onboarding.ModeOff)
	w.d.join("u1")
	w.link("u1")
	button := func() int {
		rows, err := w.a.onboardingPanelButton(w.ctx, w.guild, "server_rules")
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	for _, mode := range []string{onboarding.ModeOff, onboarding.ModeWatch} {
		w.mode(mode)
		w.steps("u1")
		w.a.onboardingPass(w.ctx)
		if w.d.writes != 0 || button() != 0 {
			t.Fatalf("%s did something", mode)
		}
	}
	w.mode(onboarding.ModeOn)
	if button() != 1 {
		t.Fatal("no button when on")
	}
	w.steps("u1")
	if !w.d.has("u1", onbMember) {
		t.Fatal("not let in")
	}
	// The rollout switch stops everything at once, and an open member stays in.
	w.flags.rows = w.flags.rows[:1]
	if err := w.a.FeatureFlags.Refresh(w.ctx); err != nil {
		t.Fatal(err)
	}
	w.unlink("u1")
	w.a.onboardingPass(w.ctx)
	if button() != 0 || !w.d.has("u1", onbMember) {
		t.Fatal("the switch did not stop onboarding")
	}
	if got := w.a.setupOnboarding(w.ctx, w.f.DiscordGuildID, "admin", onboarding.ModeOn, onbMember); !strings.Contains(got, "isn't available") {
		t.Fatal(got)
	}
}

func TestSetupOnboardingPostgres(t *testing.T) {
	w := newOnbWorld(t, onboarding.ModeOff)
	for role, want := range map[string]string{onbStaff: "staff permissions", "500000000000000099": "doesn't exist"} {
		if got := w.a.setupOnboarding(w.ctx, w.f.DiscordGuildID, "admin", onboarding.ModeOn, role); !strings.Contains(got, want) {
			t.Fatal(got)
		}
		if s, _ := w.a.Onboarding.Settings(w.ctx, w.guild); s.Mode != onboarding.ModeOff {
			t.Fatal("a refused role was saved")
		}
	}
	if got := w.a.setupOnboarding(w.ctx, w.f.DiscordGuildID, "admin", onboarding.ModeWatch, onbMember); !strings.Contains(got, "watch only") {
		t.Fatal(got)
	}
	// Answers can be removed; what Champion needs to take a role back stays.
	w.mode(onboarding.ModeOn)
	w.d.join("u1")
	w.link("u1")
	w.steps("u1")
	if err := w.a.Onboarding.ForgetAnswers(w.ctx, "u1"); err != nil {
		t.Fatal(err)
	}
	m, err := w.a.Onboarding.Member(w.ctx, w.guild, "u1")
	if err != nil || len(m.Answers) != 0 || !m.Granted {
		t.Fatalf("%+v %v", m, err)
	}
	if due, err := w.a.Onboarding.Due(w.ctx, w.guild, time.Hour, 10); err != nil || len(due) != 0 {
		t.Fatalf("due %v %v", due, err)
	}
}

// The button comes and goes on the owner's own panel, and a read that fails leaves it alone.
func TestOnboardingButtonOnInfoPanelPostgres(t *testing.T) {
	w := newInfoWorld(t)
	f := w.a1
	ch := w.channel(f, "200000000000000011", discordgo.ChannelTypeGuildText)
	var rows []discordgo.MessageComponent
	var fail error
	w.a.infoBoards.extra = func(context.Context, int64, string) ([]discordgo.MessageComponent, error) { return rows, fail }
	w.put(f, "server_rules", 200, map[string]any{"content": text("Rules", "One"), "channelId": ch, "enabled": true})
	id := w.msgs.in(ch)[0].ID
	check := func(want int) {
		t.Helper()
		if _, err := w.a.infoBoards.syncOne(context.Background(), f.InstallationID, "server_rules", true); (err != nil) != (fail != nil) {
			t.Fatal(err)
		}
		if m := w.msgs.in(ch); len(m) != 1 || m[0].ID != id || len(m[0].Components) != want {
			t.Fatalf("want %d rows: %+v", want, m)
		}
	}
	check(0)
	rows = buttonRow(onboardingPanelButtons["server_rules"])
	check(1)
	rows, fail = nil, errors.New("database is down")
	check(1)
	fail = nil
	check(0)
}
