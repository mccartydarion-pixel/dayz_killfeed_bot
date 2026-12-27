package discord

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Phase 2.2, section 2: who can read the staff alerts channel, and what the publisher does when
// the answer is not "staff only".

const (
	p22View  = int64(discordgo.PermissionViewChannel)
	p22Guild = "g-1"
)

func p22Role(id, name string, perms int64) *discordgo.Role {
	return &discordgo.Role{ID: id, Name: name, Permissions: perms}
}

func p22Overwrite(id string, kind discordgo.PermissionOverwriteType, allow, deny int64) *discordgo.PermissionOverwrite {
	return &discordgo.PermissionOverwrite{ID: id, Type: kind, Allow: allow, Deny: deny}
}

// p22GuildFixture is a server whose @everyone can see channels by default, with an ordinary
// player role, a moderator role without Discord management rights, an admin role, and Champion's
// own integration role ("r-bot": managed, and attributed to the bot by Discord's role tags, which
// p22OwnRole stands for; Phase 2.3 stopped trusting a role merely because Champion holds it).
func p22GuildFixture() *discordgo.Guild {
	return &discordgo.Guild{ID: p22Guild, OwnerID: "owner", Roles: []*discordgo.Role{
		p22Role(p22Guild, "@everyone", p22View|discordgo.PermissionSendMessages),
		p22Role("r-player", "Survivor", p22View),
		p22Role("r-mod", "Moderators", p22View|discordgo.PermissionKickMembers),
		p22Role("r-admin", "Admins", discordgo.PermissionAdministrator),
		p22Role("r-manager", "Managers", discordgo.PermissionManageGuild),
		{ID: "r-bot", Name: "Champion", Permissions: p22View, Managed: true},
	}}
}

// p22OwnRole is Discord's answer to "which roles belong to this bot": the tags of "r-bot".
func p22OwnRole() (map[string]bool, bool) { return map[string]bool{"r-bot": true}, true }

func p22Channel(overwrites ...*discordgo.PermissionOverwrite) *discordgo.Channel {
	return &discordgo.Channel{ID: "c-alerts", GuildID: p22Guild, Type: discordgo.ChannelTypeGuildText, PermissionOverwrites: overwrites}
}

func TestP22StaffAudienceOfAChannel(t *testing.T) {
	role, member := discordgo.PermissionOverwriteTypeRole, discordgo.PermissionOverwriteTypeMember
	hidden := p22Overwrite(p22Guild, role, 0, p22View)
	memberRoles := func(roles map[string][]string) func(string) ([]string, error) {
		return func(userID string) ([]string, error) {
			held, ok := roles[userID]
			if !ok {
				return nil, errors.New("member lookup failed")
			}
			return held, nil
		}
	}
	cases := []struct {
		name       string
		guild      func(*discordgo.Guild)
		channel    *discordgo.Channel
		approved   map[string]bool
		members    map[string][]string
		wantState  string
		wantReason string
		wantRoles  []string
	}{
		{name: "hidden from everyone, nobody else allowed", channel: p22Channel(hidden), wantState: StaffAudienceStaffOnly},
		{name: "hidden, the bot and the owner added by name", channel: p22Channel(hidden, p22Overwrite("bot", member, p22View, 0), p22Overwrite("owner", member, p22View, 0)), wantState: StaffAudienceStaffOnly},
		{name: "hidden, an Administrator role allowed", channel: p22Channel(hidden, p22Overwrite("r-admin", role, p22View, 0)), wantState: StaffAudienceStaffOnly},
		{name: "hidden, a Manage Server role allowed", channel: p22Channel(hidden, p22Overwrite("r-manager", role, p22View, 0)), wantState: StaffAudienceStaffOnly},
		{name: "hidden, a role mapped on the Staff page allowed", channel: p22Channel(hidden, p22Overwrite("r-mod", role, p22View, 0)), approved: map[string]bool{"r-mod": true}, wantState: StaffAudienceStaffOnly},
		{name: "hidden, Champion's own role allowed", channel: p22Channel(hidden, p22Overwrite("r-bot", role, p22View, 0)), wantState: StaffAudienceStaffOnly},

		{name: "no overwrites at all: a public channel", channel: p22Channel(), wantState: StaffAudienceNotStaffOnly, wantReason: AudienceEveryoneCanView},
		{name: "everyone explicitly allowed", channel: p22Channel(p22Overwrite(p22Guild, role, p22View, 0)), wantState: StaffAudienceNotStaffOnly, wantReason: AudienceEveryoneCanView},
		// A channel inside a private category that is not synced with it carries its own
		// overwrites only: the category's deny is not inherited.
		{name: "public child of a private category (unsynced: no deny of its own)", channel: &discordgo.Channel{ID: "c-alerts", GuildID: p22Guild, ParentID: "cat-staff", Type: discordgo.ChannelTypeGuildText,
			PermissionOverwrites: []*discordgo.PermissionOverwrite{p22Overwrite("r-admin", role, p22View, 0)}}, wantState: StaffAudienceNotStaffOnly, wantReason: AudienceEveryoneCanView},
		{name: "hidden from everyone but open to an ordinary player role", channel: p22Channel(hidden, p22Overwrite("r-player", role, p22View, 0)), wantState: StaffAudienceNotStaffOnly, wantReason: AudienceRoleCanView, wantRoles: []string{"Survivor"}},
		{name: "a moderator role that is not mapped is not staff", channel: p22Channel(hidden, p22Overwrite("r-mod", role, p22View, 0)), wantState: StaffAudienceNotStaffOnly, wantReason: AudienceRoleCanView, wantRoles: []string{"Moderators"}},
		{name: "a staff role and a broad role together", channel: p22Channel(hidden, p22Overwrite("r-admin", role, p22View, 0), p22Overwrite("r-player", role, p22View, 0)), wantState: StaffAudienceNotStaffOnly, wantReason: AudienceRoleCanView, wantRoles: []string{"Survivor"}},
		{name: "everyone is an Administrator", guild: func(g *discordgo.Guild) { g.Roles[0].Permissions |= discordgo.PermissionAdministrator }, channel: p22Channel(hidden), wantState: StaffAudienceNotStaffOnly, wantReason: AudienceEveryoneAdministrator},
		// @everyone cannot see channels by default; a role that can is then the audience.
		{name: "everyone has no View Channel, a player role has it", guild: func(g *discordgo.Guild) { g.Roles[0].Permissions = 0 }, channel: p22Channel(), wantState: StaffAudienceNotStaffOnly, wantReason: AudienceRoleCanView, wantRoles: []string{"Moderators", "Survivor"}},
		{name: "everyone has no View Channel, the player roles are denied here", guild: func(g *discordgo.Guild) { g.Roles[0].Permissions = 0 }, channel: p22Channel(
			p22Overwrite("r-player", role, 0, p22View), p22Overwrite("r-mod", role, 0, p22View), p22Overwrite("r-bot", role, 0, p22View)), wantState: StaffAudienceStaffOnly},

		{name: "a member with a staff role added by name", channel: p22Channel(hidden, p22Overwrite("u-1", member, p22View, 0)), members: map[string][]string{"u-1": {"r-admin"}}, wantState: StaffAudienceStaffOnly},
		{name: "a member with a mapped role added by name", channel: p22Channel(hidden, p22Overwrite("u-1", member, p22View, 0)), approved: map[string]bool{"r-mod": true}, members: map[string][]string{"u-1": {"r-player", "r-mod"}}, wantState: StaffAudienceStaffOnly},
		{name: "an ordinary member added by name", channel: p22Channel(hidden, p22Overwrite("u-1", member, p22View, 0)), members: map[string][]string{"u-1": {"r-player"}}, wantState: StaffAudienceNotStaffOnly, wantReason: AudienceMemberCanView},
		{name: "a member added by name who cannot be looked up", channel: p22Channel(hidden, p22Overwrite("u-gone", member, p22View, 0)), members: map[string][]string{}, wantState: StaffAudienceUnverified, wantReason: AudienceMemberUnverified},
		{name: "a member only denied by name changes nothing", channel: p22Channel(hidden, p22Overwrite("u-1", member, 0, p22View)), wantState: StaffAudienceStaffOnly},

		{name: "an allow for a role Discord does not list", channel: p22Channel(hidden, p22Overwrite("r-deleted", role, p22View, 0)), wantState: StaffAudienceUnverified, wantReason: AudienceGuildLookupFailed},
		{name: "a channel of another server", channel: &discordgo.Channel{ID: "c-x", GuildID: "g-other", Type: discordgo.ChannelTypeGuildText, PermissionOverwrites: []*discordgo.PermissionOverwrite{hidden}}, wantState: StaffAudienceUnverified, wantReason: AudienceChannelNotInGuild},
		{name: "a voice channel", channel: &discordgo.Channel{ID: "c-v", GuildID: p22Guild, Type: discordgo.ChannelTypeGuildVoice, PermissionOverwrites: []*discordgo.PermissionOverwrite{hidden}}, wantState: StaffAudienceUnverified, wantReason: AudienceNotTextChannel},
		{name: "no channel", channel: nil, wantState: StaffAudienceUnverified, wantReason: AudienceChannelLookupFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			guild := p22GuildFixture()
			if tc.guild != nil {
				tc.guild(guild)
			}
			got := ResolveStaffAudience(StaffAudienceInput{Guild: guild, Channel: tc.channel, BotID: "bot", BotRoles: []string{"r-bot"}, BotRolesKnown: true,
				Approved: tc.approved, MemberRoles: memberRoles(tc.members)}, p22OwnRole)
			if got.State != tc.wantState || got.Reason != tc.wantReason || strings.Join(got.Roles, ",") != strings.Join(tc.wantRoles, ",") {
				t.Fatalf("audience = %+v, want state %s reason %q roles %v", got, tc.wantState, tc.wantReason, tc.wantRoles)
			}
			if got.StaffOnly() != (tc.wantState == StaffAudienceStaffOnly) {
				t.Fatalf("StaffOnly() = %v for %s", got.StaffOnly(), got.State)
			}
		})
	}

	t.Run("no guild, or a guild without its @everyone role, is never staff only", func(t *testing.T) {
		if got := EvaluateStaffAudience(nil, p22Channel(hidden), "bot", nil, nil, nil); got.State != StaffAudienceUnverified {
			t.Fatalf("no guild: %+v", got)
		}
		g := p22GuildFixture()
		g.Roles = g.Roles[1:]
		if got := EvaluateStaffAudience(g, p22Channel(hidden), "bot", nil, nil, nil); got.State != StaffAudienceUnverified || got.Reason != AudienceGuildLookupFailed {
			t.Fatalf("no @everyone role: %+v", got)
		}
	})
	t.Run("more members added by name than one check may look up", func(t *testing.T) {
		ows := []*discordgo.PermissionOverwrite{hidden}
		members := map[string][]string{}
		for i := 0; i < audienceMaxMemberChecks+1; i++ {
			id := "u-" + string(rune('a'+i))
			ows = append(ows, p22Overwrite(id, member, p22View, 0))
			members[id] = []string{"r-admin"}
		}
		if got := EvaluateStaffAudience(p22GuildFixture(), p22Channel(ows...), "bot", nil, nil, memberRoles(members)); got.State != StaffAudienceUnverified || got.Reason != AudienceMemberUnverified {
			t.Fatalf("audience = %+v", got)
		}
	})
	t.Run("a nil client cannot answer", func(t *testing.T) {
		var c *Client
		if got := c.StaffOnlyAudience(context.Background(), p22Guild, "c-alerts", nil, true); got.State != StaffAudienceUnverified || got.Reason != AudienceCheckUnavailable {
			t.Fatalf("audience = %+v", got)
		}
	})
}

func p22Sends(s *countingAlertSender) int {
	n := 0
	for _, c := range s.attempts {
		n += c
	}
	return n
}

// p22Gate is a destination gate whose answer the test changes, counting how often it is asked.
type p22Gate struct {
	verdict map[string]StaffAudience
	asked   map[string]int
}

func newP22Gate() *p22Gate {
	return &p22Gate{verdict: map[string]StaffAudience{}, asked: map[string]int{}}
}

func (g *p22Gate) check(_ context.Context, _, _ int64, channelID string) StaffAudience {
	g.asked[channelID]++
	if v, ok := g.verdict[channelID]; ok {
		return v
	}
	return audienceUnverified(AudienceCheckUnavailable)
}

var (
	p22StaffOnly = StaffAudience{State: StaffAudienceStaffOnly}
	p22Public    = StaffAudience{State: StaffAudienceNotStaffOnly, Reason: AudienceEveryoneCanView}
)

const p22Secret = "Raider-77 entered zone Bunker" // stands in for private alert content

func p22GatedPublisher(t *testing.T) (*AdminAlertPublisher, *countingAlertSender, *keyedResolver, *p22Gate, *time.Time, *bytes.Buffer) {
	t.Helper()
	sender := &countingAlertSender{attempts: map[string]int{}, fail: map[string]error{}}
	resolver := newKeyedResolver()
	gate := newP22Gate()
	clock := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	p := NewAdminAlertPublisher(sender, resolver)
	p.now = func() time.Time { return clock }
	p.SetDestinationGate(gate.check)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return p, sender, resolver, gate, &clock, &logs
}

func p22Alert(p *AdminAlertPublisher, guildRowID, serverID int64) {
	p.Publish(AdminAlert{GuildRowID: guildRowID, ServerID: serverID, Kind: AlertKindZoneIntrusion, Severity: AlertWarning, Headline: "Zone intrusion", Detail: p22Secret})
	drain(p)
}

// A staff-only channel receives its alerts; a channel players can read receives none, is not
// replaced by any other channel, is asked about at a bounded rate, and does not stop another
// server's alerts.
func TestP22AlertsAreSentOnlyToAStaffOnlyChannel(t *testing.T) {
	p, sender, resolver, gate, clock, logs := p22GatedPublisher(t)
	resolver.set(7, 1, routeKeyAdminAlerts, "chan-private")
	resolver.set(8, 2, routeKeyAdminAlerts, "chan-public")
	resolver.set(7, 1, "KILLFEED", "chan-killfeed") // a public route of the same server: never a fallback
	gate.verdict["chan-private"], gate.verdict["chan-public"] = p22StaffOnly, p22Public

	for i := 0; i < 5; i++ {
		p22Alert(p, 8, 2)
		p22Alert(p, 7, 1)
	}
	if got := sender.attempts["chan-public"]; got != 0 {
		t.Fatalf("%d messages went to a channel players can read", got)
	}
	if got := sender.attempts["chan-private"]; got != 5 {
		t.Fatalf("the staff-only channel got %d of 5 alerts: an unrelated destination must be unaffected", got)
	}
	if len(sender.attempts) != 1 {
		t.Fatalf("alerts went somewhere else instead: %v", sender.attempts)
	}
	if gate.asked["chan-public"] != 1 {
		t.Fatalf("a refused channel was asked about %d times inside one recheck window", gate.asked["chan-public"])
	}
	hold, ok := p.ChannelHold("chan-public")
	if !ok || hold.State != StaffAudienceNotStaffOnly || hold.Reason != AudienceEveryoneCanView || hold.Skipped != 5 || !hold.NextCheck.Equal(clock.Add(adminAlertPrivacyRecheck)) {
		t.Fatalf("hold = %+v ok=%v", hold, ok)
	}
	if _, held := p.ChannelHold("chan-private"); held {
		t.Fatal("the staff-only channel is not held")
	}
	if strings.Contains(logs.String(), p22Secret) || strings.Contains(logs.String(), "Raider-77") {
		t.Fatalf("alert content reached the log: %s", logs.String())
	}
	if n := strings.Count(logs.String(), "admin_alert_held_not_staff_only"); n != 1 {
		t.Fatalf("the hold was logged %d times for 5 held alerts, want once", n)
	}
}

// A route that was valid when it was saved and is opened to players afterwards stops receiving
// alerts with the next one, and carries them again once it is staff-only.
func TestP22AChannelOpenedAfterMappingStopsReceivingAlerts(t *testing.T) {
	p, sender, resolver, gate, clock, _ := p22GatedPublisher(t)
	resolver.set(7, 1, routeKeyAdminAlerts, "chan-alerts")
	gate.verdict["chan-alerts"] = p22StaffOnly
	p22Alert(p, 7, 1)
	if sender.attempts["chan-alerts"] != 1 {
		t.Fatal("an authorized private alert must be sent")
	}

	gate.verdict["chan-alerts"] = StaffAudience{State: StaffAudienceNotStaffOnly, Reason: AudienceRoleCanView}
	p22Alert(p, 7, 1)
	p22Alert(p, 7, 1)
	if sender.attempts["chan-alerts"] != 1 {
		t.Fatalf("an alert was posted after the channel was opened: %d sends", sender.attempts["chan-alerts"])
	}

	// Staff-only again: the next check (one recheck interval later) lets alerts through, and
	// nothing held in between is replayed.
	gate.verdict["chan-alerts"] = p22StaffOnly
	p22Alert(p, 7, 1)
	if sender.attempts["chan-alerts"] != 1 {
		t.Fatal("inside the recheck window the channel is not asked about again")
	}
	*clock = clock.Add(adminAlertPrivacyRecheck)
	p22Alert(p, 7, 1)
	if sender.attempts["chan-alerts"] != 2 {
		t.Fatalf("a channel that is staff-only again carries alerts again: %d sends", sender.attempts["chan-alerts"])
	}
	if _, held := p.ChannelHold("chan-alerts"); held {
		t.Fatal("the hold ends when the check passes")
	}
}

// An answer Discord could not give holds the alert exactly like "public".
func TestP22UnverifiedVisibilityHoldsTheAlert(t *testing.T) {
	p, sender, resolver, _, _, _ := p22GatedPublisher(t)
	resolver.set(7, 1, routeKeyAdminAlerts, "chan-unknown") // the gate has no answer for it
	p22Alert(p, 7, 1)
	if p22Sends(sender) != 0 {
		t.Fatal("an alert was sent although nobody confirmed who can read the channel")
	}
	if hold, ok := p.ChannelHold("chan-unknown"); !ok || hold.State != StaffAudienceUnverified {
		t.Fatalf("hold = %+v ok=%v", hold, ok)
	}
}

// A faulted channel waiting for its retry is opened to players meanwhile: the retry (the probe
// send) must not happen, whether it comes from the timer or from a confirmed repair.
func TestP22QueuedRetryAfterPrivacyChangeIsNotSent(t *testing.T) {
	p, sender, resolver, gate, clock, _ := p22GatedPublisher(t)
	resolver.set(7, 1, routeKeyAdminAlerts, "chan-alerts")
	gate.verdict["chan-alerts"] = p22StaffOnly
	sender.fail["chan-alerts"] = p21MissingPermission()
	p22Alert(p, 7, 1)
	if _, faulted := p.ChannelFault("chan-alerts"); !faulted || sender.attempts["chan-alerts"] != 1 {
		t.Fatalf("setup: the first send must fault the channel (attempts=%d)", sender.attempts["chan-alerts"])
	}

	// The owner grants the bot access and, in the same change, opens the channel to a player role.
	delete(sender.fail, "chan-alerts")
	gate.verdict["chan-alerts"] = StaffAudience{State: StaffAudienceNotStaffOnly, Reason: AudienceRoleCanView}
	p.RetryNow("chan-alerts")
	p22Alert(p, 7, 1)
	*clock = clock.Add(adminAlertChannelRetry + time.Minute)
	p22Alert(p, 7, 1)
	if sender.attempts["chan-alerts"] != 1 {
		t.Fatalf("the retry posted to a channel players can read: %d attempts", sender.attempts["chan-alerts"])
	}
	// A repair confirmation makes the next alert ask again at once, and only a pass sends.
	gate.verdict["chan-alerts"] = p22StaffOnly
	if !p.RetryNow("chan-alerts") {
		t.Fatal("a held channel can be retried")
	}
	p22Alert(p, 7, 1)
	if sender.attempts["chan-alerts"] != 2 {
		t.Fatalf("after the repair the alert goes through: %d attempts", sender.attempts["chan-alerts"])
	}
	if _, faulted := p.ChannelFault("chan-alerts"); faulted {
		t.Fatal("a delivered alert ends the delivery fault")
	}
}

// Many alerts against a refused channel: one question per recheck interval, never a loop.
func TestP22RefusedChannelIsAskedAtABoundedRate(t *testing.T) {
	p, sender, resolver, gate, clock, _ := p22GatedPublisher(t)
	resolver.set(7, 1, routeKeyAdminAlerts, "chan-public")
	gate.verdict["chan-public"] = p22Public
	for minute := 0; minute < 10; minute++ {
		for i := 0; i < 20; i++ {
			p22Alert(p, 7, 1)
		}
		*clock = clock.Add(adminAlertPrivacyRecheck)
	}
	if p22Sends(sender) != 0 {
		t.Fatalf("%d alerts were sent to a public channel", p22Sends(sender))
	}
	if gate.asked["chan-public"] != 10 {
		t.Fatalf("200 alerts over 10 intervals asked %d times, want 10", gate.asked["chan-public"])
	}
	if hold, _ := p.ChannelHold("chan-public"); hold.Skipped != 200 {
		t.Fatalf("held alerts counted = %d, want 200", hold.Skipped)
	}
}
