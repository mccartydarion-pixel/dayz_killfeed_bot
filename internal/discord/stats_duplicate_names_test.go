package discord

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// f7Stats answers the by-name profile lookup with a fixed profile and records what was asked.
type f7Stats struct {
	emptyStats
	prof      *repository.PlayerProfile
	askedRow  int64
	askedName string
}

func (f *f7Stats) GetPlayerProfile(_ context.Context, guildRowID int64, name string) (*repository.PlayerProfile, error) {
	f.askedRow, f.askedName = guildRowID, name
	return f.prof, nil
}

// f7Guilds maps the Discord guild of the interaction to a guild row.
type f7Guilds struct{ rows map[string]int64 }

func (g f7Guilds) GetGuild(_ context.Context, discordGuildID string) (*repository.GuildRecord, int64, error) {
	return nil, g.rows[discordGuildID], nil
}

func (g f7Guilds) UpsertGuild(context.Context, repository.GuildRecord) (int64, error) { return 0, nil }

// F7: /stats <name> for a name several players share. The lookup is made in the guild row of
// the Discord server the command was used in, and the one private reply is the profile followed
// by the note saying how many other players share the name.
func TestF7StatsReplySaysOtherPlayersShareTheName(t *testing.T) {
	seen := time.Unix(1790000000, 0)
	for _, tc := range []struct {
		others int
		note   string
	}{
		{0, ""},
		{1, "\n\n**Shared name**\n1 other player shares this name. Showing the one seen most recently."},
		{2, "\n\n**Shared name**\n2 other players share this name. Showing the one seen most recently."},
	} {
		stats := &f7Stats{prof: &repository.PlayerProfile{DisplayName: "Twin", Kills: 2, LastSeen: seen, SameNameOthers: tc.others}}
		handler := NewStatsCommandHandler(stats, f7Guilds{rows: map[string]int64{"guild-1": 41, "guild-2": 42}}, "guild-2")
		s, rec := recordingSession(t)
		i := adminInteraction(t, "unused", memberNoPermissions)
		i.Data = discordgo.ApplicationCommandInteractionData{Name: "stats", Options: []*discordgo.ApplicationCommandInteractionDataOption{
			{Name: "player", Type: discordgo.ApplicationCommandOptionString, Value: " twin "}}}
		handler.HandleStats(s, i)
		got := onlyPrivateAnswer(t, rec, i)
		if stats.askedRow != 41 || stats.askedName != "twin" {
			t.Errorf("looked up %q in guild row %d, want \"twin\" in row 41 (the interaction's own guild)", stats.askedName, stats.askedRow)
		}
		plain := "**Last Seen**\n<t:1790000000:R>"
		if !strings.HasPrefix(got, "🏆 **Champion player profile**\n\n**Player**\nTwin\n\n") || !strings.HasSuffix(got, plain+tc.note) {
			t.Errorf("%d other(s): reply\n%s\nmust be the profile ending with %q", tc.others, got, plain+tc.note)
		}
		if tc.others == 0 && strings.Contains(got, "Shared name") {
			t.Errorf("a name nobody shares must not carry the note:\n%s", got)
		}
	}
}
