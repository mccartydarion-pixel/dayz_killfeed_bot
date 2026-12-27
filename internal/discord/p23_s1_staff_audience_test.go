package discord

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Phase 2.3, section 1: who is staff for the staff alerts channel once "a role Champion holds"
// stopped being an answer. The rule (EvaluateStaffAudienceInput, ResolveStaffAudience) first,
// then the real client over a loopback Discord (StaffOnlyAudience).

// p23Guild is p22GuildFixture plus another bot's managed role, the Booster role and a shared
// ordinary role ("Members": Champion holds it, and so does every player).
func p23Guild() *discordgo.Guild {
	g := p22GuildFixture()
	g.Roles = append(g.Roles,
		&discordgo.Role{ID: "r-otherbot", Name: "MusicBot", Permissions: p22View, Managed: true},
		&discordgo.Role{ID: "r-booster", Name: "Server Booster", Permissions: p22View, Managed: true},
		&discordgo.Role{ID: "r-members", Name: "Members", Permissions: p22View},
	)
	return g
}

// p23RolesJSON is Discord's GET /guilds/{id}/roles for p23Guild, with the role tags discordgo
// drops. botRoleOwner is the bot_id on "r-bot".
func p23RolesJSON(botRoleOwner string) string {
	return `[
 {"id":"g-1","name":"@everyone","permissions":"3072","managed":false},
 {"id":"r-player","name":"Survivor","permissions":"1024","managed":false},
 {"id":"r-mod","name":"Moderators","permissions":"1026","managed":false},
 {"id":"r-admin","name":"Admins","permissions":"8","managed":false},
 {"id":"r-manager","name":"Managers","permissions":"32","managed":false},
 {"id":"r-bot","name":"Champion","permissions":"1024","managed":true,"tags":{"bot_id":"` + botRoleOwner + `","integration_id":"int-1"}},
 {"id":"r-otherbot","name":"MusicBot","permissions":"1024","managed":true,"tags":{"bot_id":"other-bot","integration_id":"int-2"}},
 {"id":"r-booster","name":"Server Booster","permissions":"1024","managed":true,"tags":{"premium_subscriber":null}},
 {"id":"r-members","name":"Members","permissions":"1024","managed":false}
]`
}

func TestP23OwnRoleIsReadFromDiscordRoleTagsOnly(t *testing.T) {
	own, known := ownRolesFromJSON([]byte(p23RolesJSON("bot")), p22Guild, "bot")
	if !known || len(own) != 1 || !own["r-bot"] {
		t.Fatalf("own roles = %v known=%v, want exactly r-bot", own, known)
	}
	// The same list read by another bot: its role, not ours.
	if own, known := ownRolesFromJSON([]byte(p23RolesJSON("bot")), p22Guild, "other-bot"); !known || len(own) != 1 || !own["r-otherbot"] {
		t.Fatalf("another bot's view = %v known=%v", own, known)
	}
	for name, tc := range map[string]struct{ body, guild, bot string }{
		"not JSON":                          {"<html>bad gateway</html>", p22Guild, "bot"},
		"an error object, not a list":       {`{"message":"Missing Access","code":50001}`, p22Guild, "bot"},
		"a list without the @everyone role": {`[{"id":"r-bot","managed":true,"tags":{"bot_id":"bot"}}]`, p22Guild, "bot"},
		"no bot id":                         {p23RolesJSON("bot"), p22Guild, ""},
		"no guild id":                       {p23RolesJSON("bot"), "", "bot"},
	} {
		if own, known := ownRolesFromJSON([]byte(tc.body), tc.guild, tc.bot); known || len(own) != 0 {
			t.Errorf("%s: own=%v known=%v, want nothing known", name, own, known)
		}
	}
	// A role that claims the bot in its tags but is not managed, and a managed role without
	// tags, are not Champion's.
	body := `[{"id":"g-1","managed":false},{"id":"r-fake","managed":false,"tags":{"bot_id":"bot"}},{"id":"r-plain","managed":true},{"id":"r-empty","managed":true,"tags":{"bot_id":""}}]`
	if own, known := ownRolesFromJSON([]byte(body), p22Guild, "bot"); !known || len(own) != 0 {
		t.Fatalf("own=%v known=%v, want known and empty", own, known)
	}
}

func TestP23StaffAudienceRule(t *testing.T) {
	role, member := discordgo.PermissionOverwriteTypeRole, discordgo.PermissionOverwriteTypeMember
	hidden := p22Overwrite(p22Guild, role, 0, p22View)
	allow := func(id string) *discordgo.PermissionOverwrite { return p22Overwrite(id, role, p22View, 0) }
	byName := func(id string) *discordgo.PermissionOverwrite { return p22Overwrite(id, member, p22View, 0) }
	botHolds := []string{"r-bot", "r-members", "r-booster"}
	members := map[string][]string{
		"u-player": {"r-members"}, "u-admin": {"r-members", "r-admin"}, "u-mod": {"r-mod"}, "u-booster": {"r-booster", "r-members"},
	}
	lookup := func(userID string) ([]string, error) {
		held, ok := members[userID]
		if !ok {
			return nil, errors.New("member lookup failed")
		}
		return held, nil
	}
	tagsRead := func() (map[string]bool, bool) { return map[string]bool{"r-bot": true}, true }
	tagsFailed := func() (map[string]bool, bool) { return nil, false }

	cases := []struct {
		name       string
		channel    *discordgo.Channel
		approved   map[string]bool
		tags       func() (map[string]bool, bool)
		botRoles   []string
		noBotRoles bool // Champion's roles could not be read
		wantState  string
		wantReason string
		wantRoles  string
		wantAsked  int // times Discord was asked for the role tags
	}{
		// The mistake.
		{name: "a shared ordinary role is allowed", channel: p22Channel(hidden, allow("r-members")), tags: tagsRead,
			wantState: StaffAudienceNotStaffOnly, wantReason: AudienceRoleCanView, wantRoles: "Members"},
		{name: "a player added by name shares only an ordinary role with Champion", channel: p22Channel(hidden, byName("u-player")), tags: tagsRead,
			wantState: StaffAudienceNotStaffOnly, wantReason: AudienceMemberCanView},
		{name: "a shared ordinary role next to Champion's proven role", channel: p22Channel(hidden, allow("r-bot"), allow("r-members")), tags: tagsRead,
			wantState: StaffAudienceNotStaffOnly, wantReason: AudienceRoleCanView, wantRoles: "Members"},

		// Champion's own access.
		{name: "Champion added by name: no role is asked about", channel: p22Channel(hidden, byName("bot")), tags: tagsRead, wantState: StaffAudienceStaffOnly},
		{name: "Champion and the owner added by name, tags unreadable", channel: p22Channel(hidden, byName("bot"), byName("owner")), tags: tagsFailed, wantState: StaffAudienceStaffOnly},
		{name: "Champion's dedicated role, proven by its tags", channel: p22Channel(hidden, allow("r-bot")), tags: tagsRead, wantState: StaffAudienceStaffOnly, wantAsked: 1},
		{name: "Champion's dedicated role, tags unreadable", channel: p22Channel(hidden, allow("r-bot")), tags: tagsFailed,
			wantState: StaffAudienceUnverified, wantReason: AudienceBotRoleUnverified, wantAsked: 1},
		{name: "Champion's dedicated role, nobody to ask", channel: p22Channel(hidden, allow("r-bot")), tags: nil,
			wantState: StaffAudienceUnverified, wantReason: AudienceBotRoleUnverified},
		{name: "Champion's dedicated role and by name, tags unreadable: the role is still unproven", channel: p22Channel(hidden, allow("r-bot"), byName("bot")), tags: tagsFailed,
			wantState: StaffAudienceUnverified, wantReason: AudienceBotRoleUnverified, wantAsked: 1},
		{name: "the tags name another bot for the managed role Champion holds", channel: p22Channel(hidden, allow("r-bot")),
			tags:      func() (map[string]bool, bool) { return map[string]bool{}, true },
			wantState: StaffAudienceNotStaffOnly, wantReason: AudienceRoleCanView, wantRoles: "Champion", wantAsked: 1},
		{name: "the tags claim a role that is not managed", channel: p22Channel(hidden, allow("r-members")),
			tags:      func() (map[string]bool, bool) { return map[string]bool{"r-members": true}, true },
			wantState: StaffAudienceNotStaffOnly, wantReason: AudienceRoleCanView, wantRoles: "Members"},

		// Managed is not staff.
		{name: "another bot's managed role", channel: p22Channel(hidden, allow("r-otherbot")), tags: tagsRead,
			wantState: StaffAudienceNotStaffOnly, wantReason: AudienceRoleCanView, wantRoles: "MusicBot"},
		{name: "another bot's managed role, tags unreadable", channel: p22Channel(hidden, allow("r-otherbot")), tags: tagsFailed,
			wantState: StaffAudienceNotStaffOnly, wantReason: AudienceRoleCanView, wantRoles: "MusicBot"},
		{name: "the Booster role, which Champion's fixture also holds", channel: p22Channel(hidden, allow("r-booster")), tags: tagsRead,
			wantState: StaffAudienceNotStaffOnly, wantReason: AudienceRoleCanView, wantRoles: "Server Booster", wantAsked: 1},
		{name: "a booster added by name", channel: p22Channel(hidden, byName("u-booster")), tags: tagsRead,
			wantState: StaffAudienceNotStaffOnly, wantReason: AudienceMemberCanView},
		{name: "another bot's role when Champion's roles are unknown and the tags unreadable", channel: p22Channel(hidden, allow("r-otherbot")), tags: tagsFailed, noBotRoles: true,
			wantState: StaffAudienceUnverified, wantReason: AudienceBotRoleUnverified, wantAsked: 1},
		{name: "another bot's role when Champion's roles are unknown but the tags are read", channel: p22Channel(hidden, allow("r-otherbot")), tags: tagsRead, noBotRoles: true,
			wantState: StaffAudienceNotStaffOnly, wantReason: AudienceRoleCanView, wantRoles: "MusicBot", wantAsked: 1},
		{name: "an unproven role never hides a definite reader", channel: p22Channel(hidden, allow("r-bot"), allow("r-player")), tags: tagsFailed,
			wantState: StaffAudienceNotStaffOnly, wantReason: AudienceRoleCanView, wantRoles: "Survivor"},
		{name: "an unproven role never hides a member who is not staff", channel: p22Channel(hidden, allow("r-bot"), byName("u-player")), tags: tagsFailed,
			wantState: StaffAudienceNotStaffOnly, wantReason: AudienceMemberCanView},

		// Staff by independent authority, unchanged.
		{name: "a mapped moderator role", channel: p22Channel(hidden, allow("r-mod")), approved: map[string]bool{"r-mod": true}, tags: tagsRead, wantState: StaffAudienceStaffOnly},
		{name: "a mapped moderator added by name", channel: p22Channel(hidden, byName("u-mod")), approved: map[string]bool{"r-mod": true}, tags: tagsRead, wantState: StaffAudienceStaffOnly},
		{name: "the moderator role after its mapping was removed", channel: p22Channel(hidden, allow("r-mod")), tags: tagsRead,
			wantState: StaffAudienceNotStaffOnly, wantReason: AudienceRoleCanView, wantRoles: "Moderators"},
		{name: "an administrator added by name", channel: p22Channel(hidden, byName("u-admin")), tags: tagsRead, wantState: StaffAudienceStaffOnly},
		{name: "an ordinary role with an explicit allow", channel: p22Channel(hidden, allow("r-player")), tags: tagsRead,
			wantState: StaffAudienceNotStaffOnly, wantReason: AudienceRoleCanView, wantRoles: "Survivor"},

		// Category permissions: a synced child carries a copy of the category's overwrites, an
		// unsynced child only its own.
		{name: "a child synced with a private category that admits the shared role", channel: &discordgo.Channel{ID: "c-alerts", GuildID: p22Guild, ParentID: "cat-staff", Type: discordgo.ChannelTypeGuildText,
			PermissionOverwrites: []*discordgo.PermissionOverwrite{hidden, byName("bot"), allow("r-members")}}, tags: tagsRead,
			wantState: StaffAudienceNotStaffOnly, wantReason: AudienceRoleCanView, wantRoles: "Members"},
		{name: "a child synced with Champion's own private category", channel: &discordgo.Channel{ID: "c-alerts", GuildID: p22Guild, ParentID: "cat-staff", Type: discordgo.ChannelTypeGuildText,
			PermissionOverwrites: []*discordgo.PermissionOverwrite{hidden, byName("bot")}}, tags: tagsFailed, wantState: StaffAudienceStaffOnly},
		{name: "an unsynced child of a private category with no deny of its own", channel: &discordgo.Channel{ID: "c-alerts", GuildID: p22Guild, ParentID: "cat-staff", Type: discordgo.ChannelTypeGuildText,
			PermissionOverwrites: []*discordgo.PermissionOverwrite{allow("r-bot")}}, tags: tagsRead,
			wantState: StaffAudienceNotStaffOnly, wantReason: AudienceEveryoneCanView},

		// Guild mismatch.
		{name: "a channel of another server", channel: &discordgo.Channel{ID: "c-x", GuildID: "g-other", Type: discordgo.ChannelTypeGuildText,
			PermissionOverwrites: []*discordgo.PermissionOverwrite{hidden, allow("r-bot")}}, tags: tagsRead,
			wantState: StaffAudienceUnverified, wantReason: AudienceChannelNotInGuild},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			asked := 0
			var tags func() (map[string]bool, bool)
			if tc.tags != nil {
				tags = func() (map[string]bool, bool) { asked++; return tc.tags() }
			}
			in := StaffAudienceInput{Guild: p23Guild(), Channel: tc.channel, BotID: "bot", BotRoles: botHolds, BotRolesKnown: true, Approved: tc.approved, MemberRoles: lookup}
			if tc.botRoles != nil {
				in.BotRoles = tc.botRoles
			}
			if tc.noBotRoles {
				in.BotRoles, in.BotRolesKnown = nil, false
			}
			got := ResolveStaffAudience(in, tags)
			if got.State != tc.wantState || got.Reason != tc.wantReason || strings.Join(got.Roles, ",") != tc.wantRoles {
				t.Fatalf("audience = %+v, want %s/%s roles %q", got, tc.wantState, tc.wantReason, tc.wantRoles)
			}
			if asked != tc.wantAsked {
				t.Fatalf("Discord was asked for role tags %d times, want %d", asked, tc.wantAsked)
			}
		})
	}

	t.Run("a caller cannot pre-approve a role: ResolveStaffAudience ignores OwnRoles it did not read", func(t *testing.T) {
		in := StaffAudienceInput{Guild: p23Guild(), Channel: p22Channel(hidden, allow("r-bot")), BotID: "bot", BotRoles: botHolds, BotRolesKnown: true,
			OwnRoles: map[string]bool{"r-bot": true}, OwnRolesKnown: true}
		if got := ResolveStaffAudience(in, tagsFailed); got.State != StaffAudienceUnverified || got.Reason != AudienceBotRoleUnverified {
			t.Fatalf("audience = %+v", got)
		}
	})
	t.Run("a member is looked up once even when the rule is evaluated twice", func(t *testing.T) {
		calls := 0
		in := StaffAudienceInput{Guild: p23Guild(), Channel: p22Channel(hidden, allow("r-bot"), byName("u-admin")), BotID: "bot", BotRoles: botHolds, BotRolesKnown: true,
			MemberRoles: func(id string) ([]string, error) { calls++; return lookup(id) }}
		if got := ResolveStaffAudience(in, tagsRead); !got.StaffOnly() {
			t.Fatalf("audience = %+v", got)
		}
		if calls != 1 {
			t.Fatalf("member looked up %d times, want 1", calls)
		}
	})
	t.Run("the old form with Champion's role list approves nothing", func(t *testing.T) {
		got := EvaluateStaffAudience(p23Guild(), p22Channel(hidden, allow("r-bot")), "bot", botHolds, nil, lookup)
		if got.State != StaffAudienceUnverified || got.Reason != AudienceBotRoleUnverified {
			t.Fatalf("audience = %+v", got)
		}
	})
}

// p23Discord is a loopback Discord REST server for one guild and one channel.
type p23Discord struct {
	mu          sync.Mutex
	guild       *discordgo.Guild
	channel     *discordgo.Channel
	rolesBody   string
	rolesStatus int
	rolesHang   chan struct{} // when set, the roles request waits for it
	members     map[string][]string
	hits        map[string]int
	created     []discordgo.GuildChannelCreateData
}

func (d *p23Discord) hit(path string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.hits[path]
}

func (d *p23Discord) set(f func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f()
}

func (d *p23Discord) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	d.hits[r.Method+" "+r.URL.Path]++
	guild, channel, body, status, hang := d.guild, d.channel, d.rolesBody, d.rolesStatus, d.rolesHang
	d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && channel != nil && r.URL.Path == "/channels/"+channel.ID:
		_ = json.NewEncoder(w).Encode(channel)
	case r.Method == http.MethodGet && r.URL.Path == "/guilds/"+p22Guild:
		_ = json.NewEncoder(w).Encode(guild)
	case r.Method == http.MethodGet && r.URL.Path == "/guilds/"+p22Guild+"/roles":
		if hang != nil {
			select {
			case <-hang:
			case <-r.Context().Done():
			}
		}
		if status != 0 {
			w.WriteHeader(status)
		}
		_, _ = io.WriteString(w, body)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/guilds/"+p22Guild+"/members/"):
		id := strings.TrimPrefix(r.URL.Path, "/guilds/"+p22Guild+"/members/")
		d.mu.Lock()
		roles, ok := d.members[id]
		d.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"Unknown Member","code":10007}`)
			return
		}
		_ = json.NewEncoder(w).Encode(&discordgo.Member{GuildID: p22Guild, User: &discordgo.User{ID: id}, Roles: roles})
	case r.Method == http.MethodPost && r.URL.Path == "/guilds/"+p22Guild+"/channels":
		var data discordgo.GuildChannelCreateData
		_ = json.NewDecoder(r.Body).Decode(&data)
		d.mu.Lock()
		d.created = append(d.created, data)
		d.mu.Unlock()
		_ = json.NewEncoder(w).Encode(&discordgo.Channel{ID: "cat-staff", GuildID: p22Guild, Name: data.Name, Type: data.Type, PermissionOverwrites: data.PermissionOverwrites})
	default:
		http.NotFound(w, r)
	}
}

const (
	p23ChannelPath = "GET /channels/c-alerts"
	p23GuildPath   = "GET /guilds/" + p22Guild
	p23RolesPath   = "GET /guilds/" + p22Guild + "/roles"
)

// p23Client is the real client against a loopback Discord. The gateway state holds the guild,
// its channel and Champion's own member (roles "r-bot" and the shared "r-members"), as it does
// in production; the test changes Discord and the state separately to model stale data.
func p23Client(t *testing.T, overwrites ...*discordgo.PermissionOverwrite) (*Client, *p23Discord) {
	t.Helper()
	d := &p23Discord{guild: p23Guild(), channel: p22Channel(overwrites...), rolesBody: p23RolesJSON("bot"), members: map[string][]string{
		"bot": {"r-bot", "r-members"}, "u-player": {"r-members"}, "u-admin": {"r-admin"},
	}, hits: map[string]int{}}
	server := httptest.NewServer(d)
	oldGuilds, oldChannels := discordgo.EndpointGuilds, discordgo.EndpointChannels
	discordgo.EndpointGuilds, discordgo.EndpointChannels = server.URL+"/guilds/", server.URL+"/channels/"
	t.Cleanup(func() {
		d.set(func() {
			if d.rolesHang != nil {
				close(d.rolesHang)
				d.rolesHang = nil
			}
		})
		server.Close()
		discordgo.EndpointGuilds, discordgo.EndpointChannels = oldGuilds, oldChannels
	})
	client, err := New("fake-p23-token")
	if err != nil {
		t.Fatal(err)
	}
	client.session.State.User = &discordgo.User{ID: "bot"}
	client.session.DataReady, client.session.LastHeartbeatAck = true, time.Now() // the gateway is up
	stateGuild := p23Guild()
	stateGuild.Channels = []*discordgo.Channel{p22Channel(overwrites...)}
	if err := client.session.State.GuildAdd(stateGuild); err != nil {
		t.Fatal(err)
	}
	if err := client.session.State.MemberAdd(&discordgo.Member{GuildID: p22Guild, User: &discordgo.User{ID: "bot"}, Roles: []string{"r-bot", "r-members"}}); err != nil {
		t.Fatal(err)
	}
	return client, d
}

func p23Want(t *testing.T, what string, got StaffAudience, state, reason string) {
	t.Helper()
	if got.State != state || got.Reason != reason {
		t.Fatalf("%s: audience = %+v, want %s/%s", what, got, state, reason)
	}
}

func TestP23ClientSharedRoleAndDedicatedRole(t *testing.T) {
	role, member := discordgo.PermissionOverwriteTypeRole, discordgo.PermissionOverwriteTypeMember
	hidden := p22Overwrite(p22Guild, role, 0, p22View)
	ctx := context.Background()

	t.Run("a role Champion shares with players is refused, fresh and from the gateway state", func(t *testing.T) {
		c, d := p23Client(t, hidden, p22Overwrite("r-members", role, p22View, 0))
		for _, fresh := range []bool{true, false} {
			got := c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, fresh)
			p23Want(t, "shared role", got, StaffAudienceNotStaffOnly, AudienceRoleCanView)
			if len(got.Roles) != 1 || got.Roles[0] != "Members" {
				t.Fatalf("roles named = %v", got.Roles)
			}
		}
		if n := d.hit(p23RolesPath); n != 0 {
			t.Fatalf("a definite refusal asked for role tags %d times", n)
		}
	})
	t.Run("a player added by name who shares a role with Champion is refused", func(t *testing.T) {
		c, _ := p23Client(t, hidden, p22Overwrite("u-player", member, p22View, 0))
		for _, fresh := range []bool{true, false} {
			p23Want(t, "shared role member", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, fresh), StaffAudienceNotStaffOnly, AudienceMemberCanView)
		}
	})
	t.Run("Champion's dedicated role is accepted on Discord's word", func(t *testing.T) {
		c, d := p23Client(t, hidden, p22Overwrite("r-bot", role, p22View, 0))
		p23Want(t, "fresh", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, true), StaffAudienceStaffOnly, "")
		if d.hit(p23ChannelPath) != 1 || d.hit(p23GuildPath) != 1 || d.hit(p23RolesPath) != 1 {
			t.Fatalf("a fresh check reads the channel, the guild and the role tags once each: %v", d.hits)
		}
		// A second fresh check asks again: no cached approval.
		p23Want(t, "fresh again", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, true), StaffAudienceStaffOnly, "")
		if d.hit(p23RolesPath) != 2 || d.hit(p23ChannelPath) != 2 {
			t.Fatalf("a fresh check used a cached answer: %v", d.hits)
		}
		// Sends: the gateway state and the remembered tags, no request per alert.
		for i := 0; i < 20; i++ {
			p23Want(t, "send", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false), StaffAudienceStaffOnly, "")
		}
		if d.hit(p23RolesPath) != 2 || d.hit(p23ChannelPath) != 2 || d.hit(p23GuildPath) != 2 {
			t.Fatalf("20 sends made requests: %v", d.hits)
		}
	})
	t.Run("the role tags name another bot: Champion's role list does not rescue the role", func(t *testing.T) {
		c, d := p23Client(t, hidden, p22Overwrite("r-bot", role, p22View, 0))
		d.set(func() { d.rolesBody = p23RolesJSON("someone-else") })
		p23Want(t, "foreign tags", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, true), StaffAudienceNotStaffOnly, AudienceRoleCanView)
	})
	t.Run("another bot's managed role is refused", func(t *testing.T) {
		c, _ := p23Client(t, hidden, p22Overwrite("r-otherbot", role, p22View, 0))
		for _, fresh := range []bool{true, false} {
			p23Want(t, "other bot", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, fresh), StaffAudienceNotStaffOnly, AudienceRoleCanView)
		}
	})
	t.Run("Champion added by name needs no role and no tags", func(t *testing.T) {
		c, d := p23Client(t, hidden, p22Overwrite("bot", member, p22View, 0))
		d.set(func() { d.rolesStatus = http.StatusInternalServerError })
		for _, fresh := range []bool{true, false} {
			p23Want(t, "by name", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, fresh), StaffAudienceStaffOnly, "")
		}
		if n := d.hit(p23RolesPath); n != 0 {
			t.Fatalf("asked for role tags %d times", n)
		}
	})
	t.Run("a mapped moderator role is staff only while it is mapped", func(t *testing.T) {
		c, _ := p23Client(t, hidden, p22Overwrite("r-mod", role, p22View, 0))
		p23Want(t, "mapped", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", map[string]bool{"r-mod": true}, false), StaffAudienceStaffOnly, "")
		p23Want(t, "mapping removed", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false), StaffAudienceNotStaffOnly, AudienceRoleCanView)
	})
	t.Run("a channel of another server", func(t *testing.T) {
		c, d := p23Client(t, hidden)
		d.set(func() { d.channel.GuildID = "g-other" })
		p23Want(t, "guild mismatch", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, true), StaffAudienceUnverified, AudienceChannelNotInGuild)
	})
}

// The private staff category Champion's own layout creates: hidden from @everyone, Champion
// added by name (CreatePrivateGuildCategory). A channel created under it without overwrites of
// its own is synced with it, which Discord represents as a copy of the category's overwrites on
// the channel. That channel must stay staff-only with the tags unreadable and the shared role
// in Champion's list.
func TestP23ChampionsOwnPrivateCategoryStaysStaffOnly(t *testing.T) {
	c, d := p23Client(t)
	cat, err := c.CreatePrivateGuildCategory(p22Guild, "CHAMPION STAFF")
	if err != nil || cat == nil || !cat.Private {
		t.Fatalf("create: %+v %v", cat, err)
	}
	if len(d.created) != 1 {
		t.Fatalf("created = %d", len(d.created))
	}
	written := d.created[0].PermissionOverwrites
	var everyoneDenied, botByName bool
	for _, ow := range written {
		switch {
		case ow.Type == discordgo.PermissionOverwriteTypeRole && ow.ID == p22Guild && ow.Deny&p22View != 0:
			everyoneDenied = true
		case ow.Type == discordgo.PermissionOverwriteTypeMember && ow.ID == "bot" && ow.Allow&p22View != 0:
			botByName = true
		case ow.Type == discordgo.PermissionOverwriteTypeRole:
			t.Fatalf("the layout grants a role access to the staff category: %+v", ow)
		}
	}
	if !everyoneDenied || !botByName {
		t.Fatalf("the staff category is created hidden from @everyone with Champion added by name: %+v", written)
	}
	child := &discordgo.Channel{ID: "c-alerts", GuildID: p22Guild, ParentID: "cat-staff", Type: discordgo.ChannelTypeGuildText, PermissionOverwrites: written}
	d.set(func() { d.channel, d.rolesStatus = child, http.StatusInternalServerError })
	p23Want(t, "fresh", c.StaffOnlyAudience(context.Background(), p22Guild, "c-alerts", nil, true), StaffAudienceStaffOnly, "")
	if n := d.hit(p23RolesPath); n != 0 {
		t.Fatalf("Champion's own layout does not depend on the role tags, asked %d times", n)
	}
}

func TestP23UnreadableRoleTagsHoldAndRecover(t *testing.T) {
	role := discordgo.PermissionOverwriteTypeRole
	hidden := p22Overwrite(p22Guild, role, 0, p22View)
	ctx := context.Background()
	c, d := p23Client(t, hidden, p22Overwrite("r-bot", role, p22View, 0))
	clock := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	c.audience.now = func() time.Time { return clock }

	for name, f := range map[string]func(){
		"Discord answers 500":          func() { d.rolesStatus, d.rolesBody = http.StatusInternalServerError, `{"message":"internal"}` },
		"Discord answers 403":          func() { d.rolesStatus, d.rolesBody = http.StatusForbidden, `{"message":"Missing Access","code":50001}` },
		"an answer that is not a list": func() { d.rolesStatus, d.rolesBody = 0, `{"unexpected":true}` },
		"a list without @everyone":     func() { d.rolesStatus, d.rolesBody = 0, `[{"id":"r-bot","managed":true,"tags":{"bot_id":"bot"}}]` },
		"an empty body":                func() { d.rolesStatus, d.rolesBody = 0, `` },
	} {
		d.set(f)
		p23Want(t, name, c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, true), StaffAudienceUnverified, AudienceBotRoleUnverified)
	}

	// Sends while the tags cannot be read: held, and Discord is asked at a bounded rate.
	before := d.hit(p23RolesPath)
	for i := 0; i < 50; i++ {
		p23Want(t, "send while unreadable", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false), StaffAudienceUnverified, AudienceBotRoleUnverified)
	}
	if n := d.hit(p23RolesPath) - before; n != 0 {
		t.Fatalf("50 sends inside the failure window asked %d times, want 0 (the fresh check just failed)", n)
	}
	// Discord recovers. A send inside the window is still held (the failure is remembered, never
	// an approval); a fresh check asks at once; after the window a send asks by itself.
	d.set(func() { d.rolesStatus, d.rolesBody = 0, p23RolesJSON("bot") })
	p23Want(t, "send inside the failure window", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false), StaffAudienceUnverified, AudienceBotRoleUnverified)
	clock = clock.Add(ownRoleFailureTTL)
	p23Want(t, "send after the failure window", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false), StaffAudienceStaffOnly, "")

	d.set(func() { d.rolesStatus = http.StatusInternalServerError })
	p23Want(t, "a fresh check never reuses the remembered approval", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, true), StaffAudienceUnverified, AudienceBotRoleUnverified)
	p23Want(t, "and its failure replaces the remembered approval for sends", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false), StaffAudienceUnverified, AudienceBotRoleUnverified)
}

func TestP23RoleTagsLookupIsBounded(t *testing.T) {
	role := discordgo.PermissionOverwriteTypeRole
	c, d := p23Client(t, p22Overwrite(p22Guild, role, 0, p22View), p22Overwrite("r-bot", role, p22View, 0))
	d.set(func() { d.rolesHang = make(chan struct{}) })
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	got := c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, true)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("the check waited %s for a request that never answers", elapsed)
	}
	p23Want(t, "a request that never answers", got, StaffAudienceUnverified, AudienceBotRoleUnverified)
	// A cancelled caller gets no answer at all.
	done, stop := context.WithCancel(context.Background())
	stop()
	p23Want(t, "cancelled", c.StaffOnlyAudience(done, p22Guild, "c-alerts", nil, true), StaffAudienceUnverified, AudienceCheckUnavailable)
}

// Stale data. The remembered role tags and the gateway state may be behind Discord; neither may
// turn into an approval that Discord would not give now.
func TestP23StaleRoleAndMemberDataNeverApproves(t *testing.T) {
	role, member := discordgo.PermissionOverwriteTypeRole, discordgo.PermissionOverwriteTypeMember
	hidden := p22Overwrite(p22Guild, role, 0, p22View)
	ctx := context.Background()

	t.Run("Champion was removed and invited again: the old role's approval does not carry over", func(t *testing.T) {
		c, d := p23Client(t, hidden, p22Overwrite("r-bot", role, p22View, 0))
		clock := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
		c.audience.now = func() time.Time { return clock }
		p23Want(t, "before", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, true), StaffAudienceStaffOnly, "")
		// The channel now admits a new managed role "r-bot2" that Discord attributes to another
		// bot; the remembered answer knows nothing about it.
		newRole := &discordgo.Role{ID: "r-bot2", Name: "Imposter", Permissions: p22View, Managed: true}
		open := p22Channel(hidden, p22Overwrite("r-bot2", role, p22View, 0))
		d.set(func() {
			d.guild.Roles = append(d.guild.Roles, newRole)
			d.channel = open
			d.rolesBody = strings.Replace(p23RolesJSON("bot"), `]`, `,{"id":"r-bot2","name":"Imposter","permissions":"1024","managed":true,"tags":{"bot_id":"other-bot"}}]`, 1)
		})
		c.session.State.Lock()
		g := c.session.State.Guilds[0]
		g.Roles = append(g.Roles, newRole)
		g.Channels[0].PermissionOverwrites = open.PermissionOverwrites
		c.session.State.Unlock()
		_ = c.session.State.MemberAdd(&discordgo.Member{GuildID: p22Guild, User: &discordgo.User{ID: "bot"}, Roles: []string{"r-bot", "r-bot2"}})
		p23Want(t, "send with a remembered answer", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false), StaffAudienceNotStaffOnly, AudienceRoleCanView)
		p23Want(t, "fresh", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, true), StaffAudienceNotStaffOnly, AudienceRoleCanView)
		// The opposite direction: a role created after the remembered answer that IS Champion's
		// is refused until Discord is asked again, then accepted.
		d.set(func() { d.rolesBody = strings.Replace(d.rolesBody, `"bot_id":"other-bot"}}]`, `"bot_id":"bot"}}]`, 1) })
		p23Want(t, "send before the remembered answer expires", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false), StaffAudienceNotStaffOnly, AudienceRoleCanView)
		clock = clock.Add(ownRoleCacheTTL)
		p23Want(t, "send after it expired", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false), StaffAudienceStaffOnly, "")
	})

	t.Run("a member added by name lost the staff role: the very next send is held", func(t *testing.T) {
		for _, intent := range []bool{false, true} {
			c, d := p23Client(t, hidden, p22Overwrite("u-admin", member, p22View, 0))
			if intent {
				c.session.Identify.Intents |= discordgo.IntentsGuildMembers
			}
			// The gateway state says the member is an administrator (seeded by an earlier lookup;
			// without the Guild Members intent nothing ever corrects it). It is not believed.
			_ = c.session.State.MemberAdd(&discordgo.Member{GuildID: p22Guild, User: &discordgo.User{ID: "u-admin"}, Roles: []string{"r-admin"}})
			for i := 0; i < 3; i++ {
				p23Want(t, "while still staff", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false), StaffAudienceStaffOnly, "")
			}
			d.set(func() { d.members["u-admin"] = []string{"r-members"} })
			p23Want(t, "the next send", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false), StaffAudienceNotStaffOnly, AudienceMemberCanView)
			p23Want(t, "fresh", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, true), StaffAudienceNotStaffOnly, AudienceMemberCanView)
			d.set(func() { delete(d.members, "u-admin") })
			p23Want(t, "the member left the server", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false), StaffAudienceUnverified, AudienceMemberUnverified)
		}
	})
	t.Run("the staff role itself lost Administrator", func(t *testing.T) {
		c, _ := p23Client(t, hidden, p22Overwrite("r-admin", role, p22View, 0))
		p23Want(t, "before", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false), StaffAudienceStaffOnly, "")
		_ = c.session.State.RoleAdd(p22Guild, &discordgo.Role{ID: "r-admin", Name: "Admins", Permissions: p22View})
		p23Want(t, "after", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false), StaffAudienceNotStaffOnly, AudienceRoleCanView)
	})
	t.Run("the gateway is down and the channel was opened meanwhile: a send does not believe the state", func(t *testing.T) {
		for name, down := range map[string]func(*discordgo.Session) (undo func()){
			"disconnected": func(s *discordgo.Session) func() { s.DataReady = false; return func() {} },
			"no heartbeat answer": func(s *discordgo.Session) func() {
				s.LastHeartbeatAck = time.Now().Add(-audienceGatewayMaxSilence)
				return func() {}
			},
			"reconnecting": func(s *discordgo.Session) func() { s.Lock(); return s.Unlock },
		} {
			c, d := p23Client(t, hidden, p22Overwrite("bot", member, p22View, 0))
			d.set(func() { d.channel = p22Channel(hidden, p22Overwrite("r-members", role, p22View, 0)) })
			p23Want(t, name+": connected, the state answers", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false), StaffAudienceStaffOnly, "")
			undo := down(c.session)
			p23Want(t, name, c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false), StaffAudienceNotStaffOnly, AudienceRoleCanView)
			undo()
		}
	})
	t.Run("a role change drops the remembered role owners at once", func(t *testing.T) {
		c, d := p23Client(t, hidden, p22Overwrite("r-bot", role, p22View, 0))
		p23Want(t, "send", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false), StaffAudienceStaffOnly, "")
		c.audience.forget(p22Guild)
		d.set(func() { d.rolesBody = p23RolesJSON("someone-else") })
		p23Want(t, "send after the event", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false), StaffAudienceNotStaffOnly, AudienceRoleCanView)
		handlers := reflect.ValueOf(c.session).Elem().FieldByName("handlers")
		for _, event := range []string{"GUILD_ROLE_CREATE", "GUILD_ROLE_DELETE", "GUILD_CREATE", "GUILD_DELETE"} {
			if v := handlers.MapIndex(reflect.ValueOf(event)); !v.IsValid() || v.Len() == 0 {
				t.Errorf("nothing listens to %s", event)
			}
		}
	})
	t.Run("an answer asked for before a role change is not remembered after it", func(t *testing.T) {
		c, d := p23Client(t, hidden, p22Overwrite("r-bot", role, p22View, 0))
		hang := make(chan struct{})
		d.set(func() { d.rolesHang = hang })
		done := make(chan StaffAudience)
		go func() { done <- c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false) }()
		for d.hit(p23RolesPath) == 0 {
			time.Sleep(time.Millisecond)
		}
		c.audience.forget(p22Guild)
		d.set(func() { d.rolesHang = nil })
		close(hang)
		<-done
		_ = c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false)
		if n := d.hit(p23RolesPath); n != 2 {
			t.Fatalf("role tags read %d times, want 2", n)
		}
	})
	t.Run("rate limited: held at once, not after a sleep", func(t *testing.T) {
		c, d := p23Client(t, hidden, p22Overwrite("r-bot", role, p22View, 0))
		d.set(func() {
			d.rolesStatus, d.rolesBody = http.StatusTooManyRequests, `{"message":"rate limited","retry_after":30,"global":false}`
		})
		start := time.Now()
		p23Want(t, "rate limited", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, true), StaffAudienceUnverified, AudienceBotRoleUnverified)
		if e := time.Since(start); e > 5*time.Second {
			t.Fatalf("waited %s", e)
		}
	})
	t.Run("the channel was opened and the gateway state is current", func(t *testing.T) {
		c, _ := p23Client(t, hidden, p22Overwrite("bot", member, p22View, 0))
		p23Want(t, "private", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false), StaffAudienceStaffOnly, "")
		c.session.State.Lock()
		ch := c.session.State.Guilds[0].Channels[0]
		ch.PermissionOverwrites = append(ch.PermissionOverwrites, p22Overwrite("r-members", role, p22View, 0))
		c.session.State.Unlock()
		p23Want(t, "opened to the shared role", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, false), StaffAudienceNotStaffOnly, AudienceRoleCanView)
	})
	t.Run("Champion is no longer in the server", func(t *testing.T) {
		c, d := p23Client(t, hidden, p22Overwrite("bot", member, p22View, 0))
		d.set(func() { d.channel = nil })
		p23Want(t, "fresh", c.StaffOnlyAudience(ctx, p22Guild, "c-alerts", nil, true), StaffAudienceUnverified, AudienceChannelLookupFailed)
	})
}

// A held retry with the real publisher and the real client: the staff alerts channel admits
// Champion's role and the tags cannot be read, so the alert is held; nothing is posted there or
// elsewhere, the body is not logged, the hold is not replayed, and the next alert after the tags
// are readable is posted exactly once.
func TestP23HeldRetryIsNotReplayedAndAValidRouteDeliversOnce(t *testing.T) {
	role := discordgo.PermissionOverwriteTypeRole
	c, d := p23Client(t, p22Overwrite(p22Guild, role, 0, p22View), p22Overwrite("r-bot", role, p22View, 0))
	d.set(func() { d.rolesStatus = http.StatusServiceUnavailable })
	p, sender, resolver, _, clock, logs := p22GatedPublisher(t)
	c.audience.now = func() time.Time { return *clock }
	resolver.set(7, 1, routeKeyAdminAlerts, "c-alerts")
	resolver.set(7, 1, "KILLFEED", "chan-killfeed")
	p.SetDestinationGate(func(ctx context.Context, _, _ int64, channelID string) StaffAudience {
		return c.StaffOnlyAudience(ctx, p22Guild, channelID, nil, false)
	})

	for i := 0; i < 3; i++ {
		p22Alert(p, 7, 1)
	}
	if n := p22Sends(sender); n != 0 {
		t.Fatalf("%d alerts were posted while Champion's role could not be confirmed", n)
	}
	hold, ok := p.ChannelHold("c-alerts")
	if !ok || hold.State != StaffAudienceUnverified || hold.Reason != AudienceBotRoleUnverified || hold.Skipped != 3 {
		t.Fatalf("hold = %+v ok=%v", hold, ok)
	}
	// The owner presses Retry while Discord still cannot be asked: asked again, still held.
	p.RetryNow("c-alerts")
	p22Alert(p, 7, 1)
	if n := p22Sends(sender); n != 0 {
		t.Fatalf("a retry posted %d alerts to an unverified channel", n)
	}
	// Discord answers again. The next alert is posted once; the four held ones are gone.
	d.set(func() { d.rolesStatus = 0 })
	*clock = clock.Add(adminAlertPrivacyRecheck)
	p22Alert(p, 7, 1)
	if sender.attempts["c-alerts"] != 1 || len(sender.attempts) != 1 {
		t.Fatalf("after recovery exactly one alert goes to the staff channel and nothing anywhere else: %v", sender.attempts)
	}
	if _, held := p.ChannelHold("c-alerts"); held {
		t.Fatal("the hold ends when the check passes")
	}
	if strings.Contains(logs.String(), p22Secret) || strings.Contains(logs.String(), "Raider-77") {
		t.Fatalf("alert content reached the log: %s", logs.String())
	}
}
