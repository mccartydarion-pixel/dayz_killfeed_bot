package discord

import (
	"testing"

	"github.com/bwmarrin/discordgo"
)

// In Discord a role or member that is allowed to write wins over an @everyone that is not. A panel
// channel is read-only, so nothing the category allows may let anyone but Champion write in it.
func TestPanelChannelIsReadOnlyForEveryRole(t *testing.T) {
	const write = discordgo.PermissionSendMessages | discordgo.PermissionCreatePublicThreads | discordgo.PermissionCreatePrivateThreads | discordgo.PermissionSendMessagesInThreads
	const see = discordgo.PermissionViewChannel
	role, member := discordgo.PermissionOverwriteTypeRole, discordgo.PermissionOverwriteTypeMember
	parent := []*discordgo.PermissionOverwrite{
		{ID: "guild", Type: role, Deny: see, Allow: discordgo.PermissionSendMessages},
		{ID: "verified", Type: role, Allow: see | write | discordgo.PermissionAddReactions},
		{ID: "muted", Type: role, Deny: write},
		{ID: "friend", Type: member, Allow: see | discordgo.PermissionSendMessages},
		{ID: "bot", Type: member, Allow: see, Deny: discordgo.PermissionSendMessages},
		nil,
	}
	got := map[string]*discordgo.PermissionOverwrite{}
	for _, o := range panelOverwrites(parent, "guild", "bot") {
		if got[o.ID] != nil {
			t.Fatalf("%s twice", o.ID)
		}
		got[o.ID] = o
		if o.ID != "bot" && o.Allow&write != 0 {
			t.Errorf("%s may write: %d", o.ID, o.Allow&write)
		}
	}
	if len(got) != 5 {
		t.Fatalf("%d entries, want 5", len(got))
	}
	if e := got["guild"]; e.Deny&write != write || e.Deny&see == 0 {
		t.Errorf("@everyone: %+v", e)
	}
	if v := got["verified"]; v.Allow != see|discordgo.PermissionAddReactions {
		t.Errorf("what has nothing to do with writing changed: %+v", v)
	}
	if b := got["bot"]; b.Allow&panelBotPermissions != panelBotPermissions || b.Deny&panelBotPermissions != 0 {
		t.Errorf("Champion can't use its own channel: %+v", b)
	}
	if parent[1].Allow&write != write {
		t.Error("the category's own entry was changed")
	}
}
