//go:build integration

package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// panelDiscord is one Discord server that remembers its channels and messages.
type panelDiscord struct {
	mu       sync.Mutex
	guild    string
	n        int
	roles    []*discordgo.Role
	channels []*discordgo.Channel
	messages map[string][]*discordgo.Message
	edits    int
	refuse   error // every write fails with it
	refused  int
}

func (d *panelDiscord) write() error {
	if d.refuse != nil {
		d.refused++
	}
	d.n++
	return d.refuse
}
func (d *panelDiscord) BotUserID() string                               { return "900000000000000009" }
func (d *panelDiscord) GuildOwnerID(string) (string, error)             { return "owner", nil }
func (d *panelDiscord) GuildMemberRoleAdd(string, string, string) error { return nil }
func (d *panelDiscord) GuildRoles(string) ([]*discordgo.Role, error)    { return d.roles, nil }
func (d *panelDiscord) GuildRoleCreate(_ string, p *discordgo.RoleParams) (*discordgo.Role, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.write(); err != nil {
		return nil, err
	}
	r := &discordgo.Role{ID: fmt.Sprint(7000 + d.n), Name: p.Name}
	d.roles = append(d.roles, r)
	return r, nil
}
func (d *panelDiscord) GuildChannels(guild string) ([]*discordgo.Channel, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if guild != d.guild {
		return nil, fmt.Errorf("asked about Discord server %s", guild)
	}
	return slices.Clone(d.channels), nil
}
func (d *panelDiscord) GuildChannelCreateComplex(guild string, c discordgo.GuildChannelCreateData) (*discordgo.Channel, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.write(); err != nil {
		return nil, err
	}
	ch := &discordgo.Channel{ID: fmt.Sprint(8000 + d.n), GuildID: guild, Name: c.Name, Type: c.Type, Topic: c.Topic, ParentID: c.ParentID, PermissionOverwrites: c.PermissionOverwrites}
	d.channels = append(d.channels, ch)
	return ch, nil
}
func (d *panelDiscord) ChannelDelete(id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.channels = slices.DeleteFunc(d.channels, func(c *discordgo.Channel) bool { return c.ID == id })
	delete(d.messages, id)
	return nil
}
func (d *panelDiscord) known(channel string) error {
	if !slices.ContainsFunc(d.channels, func(c *discordgo.Channel) bool { return c.ID == channel }) {
		return deskRESTError(404, discordgo.ErrCodeUnknownChannel)
	}
	return nil
}
func asReceived(components []discordgo.MessageComponent) []discordgo.MessageComponent {
	var out []discordgo.MessageComponent
	for _, c := range components {
		row := c.(discordgo.ActionsRow)
		received := &discordgo.ActionsRow{}
		for _, b := range row.Components {
			button := b.(discordgo.Button)
			received.Components = append(received.Components, &button)
		}
		out = append(out, received)
	}
	return out
}
func (d *panelDiscord) ChannelMessageSendComplex(channel string, m *discordgo.MessageSend) (*discordgo.Message, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.known(channel); err != nil {
		return nil, err
	}
	if err := d.write(); err != nil {
		return nil, err
	}
	msg := &discordgo.Message{ID: fmt.Sprint(9000 + d.n), ChannelID: channel, Embeds: m.Embeds, Components: asReceived(m.Components), Author: &discordgo.User{ID: d.BotUserID()}}
	if d.messages == nil {
		d.messages = map[string][]*discordgo.Message{}
	}
	d.messages[channel] = append(d.messages[channel], msg)
	return msg, nil
}
func (d *panelDiscord) ChannelMessages(channel string, _ int) ([]*discordgo.Message, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.messages[channel]), d.known(channel)
}
func (d *panelDiscord) ChannelMessage(channel, id string) (*discordgo.Message, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.known(channel); err != nil {
		return nil, err
	}
	for _, m := range d.messages[channel] {
		if m.ID == id {
			return m, nil
		}
	}
	return nil, deskRESTError(404, discordgo.ErrCodeUnknownMessage)
}
func (d *panelDiscord) ChannelMessageEditComplex(e *discordgo.MessageEdit) (*discordgo.Message, error) {
	m, err := d.ChannelMessage(e.Channel, e.ID)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.edits++
	m.Embeds, m.Components = *e.Embeds, asReceived(*e.Components)
	return m, nil
}

func TestSupportPanel(t *testing.T) {
	w := newFactionWorld(t)
	ctx := context.Background()
	w.a.supportRepo = repository.NewSupportTicketRepository(w.a.DB.Pool)
	w.a.Permissions = repository.NewPermissionsRepository(w.a.DB.Pool)
	w.a.ClientAdmin = repository.NewClientAdminRepository(w.a.DB.Pool)
	w.a.saasAdminActionLimiter = newSaaSRateLimiter(time.Hour, 100000)
	w.a.registerUpgradeRoutes("/api/saas/organizations/{organizationID}/installations/{installationID}/admin")
	first, second := w.a1, w.secondServer(w.a1)
	guild, _ := w.gameContext(first)
	// The desk works on every Discord server of the database; other tests' servers are not this one's.
	if _, err := w.a.DB.Pool.Exec(ctx, `UPDATE upgrade_settings SET settings = settings || '{"supportTickets":false}' WHERE server_id NOT IN (SELECT id FROM game_servers WHERE guild_id=$1)`, guild); err != nil {
		t.Fatal(err)
	}
	if _, err := w.a.DB.Pool.Exec(ctx, `DELETE FROM support_panels`); err != nil {
		t.Fatal(err)
	}

	d := &panelDiscord{guild: first.DiscordGuildID}
	// An owner's own category and channel with the same names: never adopted or changed.
	owned := []*discordgo.Channel{
		{ID: "own-category", Name: discord.SupportCategoryName, Type: discordgo.ChannelTypeGuildCategory},
		{ID: "own-channel", Name: discord.SupportPanelChannelName, Type: discordgo.ChannelTypeGuildText, ParentID: "own-category"},
	}
	d.channels = slices.Clone(owned)
	roles := repository.NewShopConfirmationRepository(w.a.DB.Pool)
	now := time.Now()
	worker := func() *supportDesk {
		desk := newSupportDesk(w.a.supportRepo, roles, d, "", &sync.Mutex{})
		desk.now = func() time.Time { return now }
		return desk
	}
	// panels is the desk's panel step until nothing is due (other tests' tickets stay out of it).
	panels := func(desk *supportDesk) error {
		for {
			if more, err := desk.nextPanel(ctx); err != nil || !more {
				return err
			}
		}
	}
	pass := func() {
		t.Helper()
		now = now.Add(time.Second)
		if err := panels(worker()); err != nil {
			t.Fatal(err)
		}
	}
	save := func(f installationFixture, on bool) {
		t.Helper()
		s := repository.DefaultUpgradeSettings()
		s.SupportTickets = on
		w.expect(w.do(http.MethodPut, fmt.Sprintf("/api/saas/organizations/%d/installations/%d/admin/upgrades", f.OrgID, f.InstallationID), first.OwnerDiscordID, s), 200, "save the switch")
	}
	// panel checks there is one category, one channel and one message by the bot, and returns them.
	panel := func(what string, open bool) (channel *discordgo.Channel, message *discordgo.Message) {
		t.Helper()
		var categories, channels []*discordgo.Channel
		for _, c := range d.channels {
			switch {
			case slices.Contains(owned, c):
			case c.Type == discordgo.ChannelTypeGuildCategory:
				categories = append(categories, c)
			default:
				channels = append(channels, c)
			}
		}
		if len(categories) != 1 || len(channels) != 1 || len(d.messages[channels[0].ID]) != 1 {
			t.Fatalf("%s: %d categories, %d channels, messages %v", what, len(categories), len(channels), d.messages)
		}
		channel, message = channels[0], d.messages[channels[0].ID][0]
		button := message.Components[0].(*discordgo.ActionsRow).Components[0].(*discordgo.Button)
		if channel.ParentID != categories[0].ID || channel.Name != "support" || button.Label != "Open support" || button.CustomID != discord.TicketOpenButtonID || button.Disabled == open {
			t.Fatalf("%s: channel %+v button %+v", what, channel, button)
		}
		return channel, message
	}

	pass()
	if len(d.channels) != len(owned) || len(d.roles) != 0 {
		t.Fatalf("tickets are off, but Discord changed: %v %v", d.channels, d.roles)
	}

	// Discord refuses: the save works, the attempts are spaced out, and it recovers.
	d.refuse = errors.New("missing permissions")
	save(first, true)
	pass()
	pass()
	if d.refused != 1 {
		t.Fatalf("%d attempts in two passes, want 1", d.refused)
	}
	now = now.Add(2 * time.Minute)
	pass()
	if d.refused != 2 || len(d.channels) != len(owned) {
		t.Fatalf("%d attempts after the wait, channels %v", d.refused, d.channels)
	}
	d.refuse = nil
	save(first, true) // a save tries again at once
	pass()
	channel, message := panel("switched on", true)
	everyone := channel.PermissionOverwrites[0]
	if everyone.ID != d.guild || everyone.Allow&discordgo.PermissionViewChannel == 0 || everyone.Deny&discordgo.PermissionSendMessages == 0 {
		t.Fatalf("players must read and not write: %+v", everyone)
	}
	for _, want := range []string{"Only you and staff", "/link", "Issue with order"} {
		if !strings.Contains(message.Embeds[0].Description, want) {
			t.Fatalf("the embed does not say %q: %s", want, message.Embeds[0].Description)
		}
	}

	// Repeats, restarts and a second game server add and edit nothing.
	save(first, true)
	save(second, true)
	pass()
	now = now.Add(time.Hour)
	pass()
	if same, m := panel("repeated", true); same != channel || m != message || d.edits != 0 {
		t.Fatalf("the panel was replaced or edited (%d edits)", d.edits)
	}

	// Somebody deletes the message, then the channel, then everything: each comes back once.
	d.messages[channel.ID] = nil
	now = now.Add(time.Hour)
	pass()
	if same, m := panel("deleted message", true); same != channel || m == message {
		t.Fatal("the message did not come back in its channel")
	}
	_ = d.ChannelDelete(channel.ID)
	save(first, true)
	pass()
	channel, _ = panel("deleted channel", true)
	category := channel.ParentID
	_ = d.ChannelDelete(channel.ID)
	_ = d.ChannelDelete(category)
	save(first, true)
	pass()
	channel, message = panel("deleted category", true)

	// A crash before anything was recorded: the bot finds its own category, channel and message.
	if _, err := w.a.DB.Pool.Exec(ctx, `UPDATE support_panels SET channel_id=NULL, message_id=NULL, shown='', check_after='epoch' WHERE guild_id=$1`, guild); err != nil {
		t.Fatal(err)
	}
	if _, err := w.a.DB.Pool.Exec(ctx, `UPDATE shop_ticket_discord_setup SET support_category_id=NULL WHERE guild_id=$1`, guild); err != nil {
		t.Fatal(err)
	}
	pass()
	if same, m := panel("nothing recorded", true); same != channel || m != message {
		t.Fatal("a second panel was made")
	}

	// Closed only when the last server is switched off; nothing is deleted, and it opens again.
	save(first, false)
	pass()
	panel("one of two off", true)
	save(second, false)
	pass()
	if same, m := panel("all off", false); same != channel || m != message || !strings.Contains(m.Embeds[0].Title, "closed") {
		t.Fatalf("closed panel %+v", m.Embeds[0])
	}
	save(second, true)
	pass()
	panel("on again", true)

	// Several workers at once, with everything gone.
	_ = d.ChannelDelete(channel.ID)
	_ = d.ChannelDelete(channel.ParentID)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		desk := worker()
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = w.a.supportRepo.QueuePanel(ctx, w.serverID(first))
			if err := panels(desk); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	now = now.Add(time.Hour)
	pass()
	channel, _ = panel("four workers", true)

	// A full category is an error to retry, not a channel elsewhere. Deleted while off: stays gone.
	_ = d.ChannelDelete(channel.ID)
	for i := 0; i < 50; i++ {
		d.channels = append(d.channels, &discordgo.Channel{ID: fmt.Sprint("filler-", i), ParentID: channel.ParentID})
	}
	before := len(d.channels)
	save(second, true)
	pass()
	if len(d.channels) != before {
		t.Fatal("a channel was created in or beside a full category")
	}
	d.channels = d.channels[:before-50]
	save(second, false)
	pass()
	now = now.Add(48 * time.Hour)
	pass()
	if len(d.channels) != before-50 {
		t.Fatalf("a deleted panel came back while tickets are off: %v", d.channels)
	}
	for _, c := range owned {
		if !slices.Contains(d.channels, c) || len(d.messages[c.ID]) != 0 {
			t.Fatalf("the owner's own %s was touched", c.Name)
		}
	}
}

func (w *factionWorld) serverID(f installationFixture) int64 {
	_, server := w.gameContext(f)
	return server
}
