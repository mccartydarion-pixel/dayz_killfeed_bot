package discord

import (
	"context"
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/tournament"
)

// Phase 2.3, section 1: a tournament's staff ping goes to the staff alerts channel. When that
// route exists but may not be used (not staff-only, or not confirmed), the ping was posted in the
// tournament's own public channel instead. It is held; a server with no staff alerts route keeps
// getting it in the tournament's channel.
func TestP23HeldTournamentStaffPingIsNotPostedPublicly(t *testing.T) {
	for _, tc := range []struct {
		name, channel string
		held          bool
		want          string
	}{
		{"a staff-only route", "admins", false, "admins"},
		{"a held route", "", true, ""},
		{"no staff alerts route", "", false, "public-tournament"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender := &p23PingSender{}
			a := NewTournamentAnnouncer(sender, nil, nil, func(context.Context, *tournament.Tournament) (string, bool) { return tc.channel, tc.held },
				func(context.Context, *tournament.Tournament) string { return "Chernarus" }, "example.test")
			tr := sampleTournament(t)
			tr.DiscordChannelID = "public-tournament"
			a.Notify(context.Background(), tr, []tournament.Event{{Kind: tournament.EvAdminPing, Text: "KA-M is not allowed."}})
			got := ""
			if len(sender.channels) == 1 {
				got = sender.channels[0]
			}
			if len(sender.channels) > 1 || got != tc.want {
				t.Fatalf("posted to %v, want %q", sender.channels, tc.want)
			}
		})
	}
}

type p23PingSender struct {
	fakeTournamentSender
	channels []string
}

func (s *p23PingSender) Send(channelID string, msg *discordgo.MessageSend) (*discordgo.Message, error) {
	s.channels = append(s.channels, channelID)
	return s.fakeTournamentSender.Send(channelID, msg)
}
