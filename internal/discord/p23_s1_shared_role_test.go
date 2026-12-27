package discord

import (
	"testing"

	"github.com/bwmarrin/discordgo"
)

// Phase 2.3, section 1. A role is not staff because Champion also holds it. Champion's role list
// was passed to the audience check as trusted, so an ordinary role shared by the bot and by
// players (a colour role, a "Bots & Members" role, a role given to everyone on join) opened the
// staff alerts channel to those players and was still judged STAFF_ONLY.
//
// The fixture: the channel is hidden from @everyone; "Survivor" is an ordinary role with no
// staff authority and no Staff-page mapping, held by Champion and by a player.
func TestP23SharedOrdinaryRoleIsNotStaffBecauseChampionHoldsIt(t *testing.T) {
	role, member := discordgo.PermissionOverwriteTypeRole, discordgo.PermissionOverwriteTypeMember
	hidden := p22Overwrite(p22Guild, role, 0, p22View)
	botHolds := []string{"r-bot", "r-player"}
	players := func(userID string) ([]string, error) { return []string{"r-player"}, nil }

	t.Run("the shared role is allowed to view the channel", func(t *testing.T) {
		got := EvaluateStaffAudience(p22GuildFixture(), p22Channel(hidden, p22Overwrite("r-player", role, p22View, 0)), "bot", botHolds, nil, players)
		if got.State != StaffAudienceNotStaffOnly || got.Reason != AudienceRoleCanView {
			t.Fatalf("a channel open to an ordinary role Champion also holds: got %s/%s, want %s/%s", got.State, got.Reason, StaffAudienceNotStaffOnly, AudienceRoleCanView)
		}
		if len(got.Roles) != 1 || got.Roles[0] != "Survivor" {
			t.Fatalf("roles named = %v, want [Survivor]", got.Roles)
		}
	})

	t.Run("an ordinary member is added by name and shares only that role with Champion", func(t *testing.T) {
		got := EvaluateStaffAudience(p22GuildFixture(), p22Channel(hidden, p22Overwrite("u-player", member, p22View, 0)), "bot", botHolds, nil, players)
		if got.State != StaffAudienceNotStaffOnly || got.Reason != AudienceMemberCanView {
			t.Fatalf("a member whose only overlap with Champion is an ordinary role: got %s/%s, want %s/%s", got.State, got.Reason, StaffAudienceNotStaffOnly, AudienceMemberCanView)
		}
	})
}
