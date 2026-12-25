package discord

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/tournament"
)

// fakeNames is a PlayerNameLookup over fixed rows, per guild.
type fakeNames struct {
	byGuild map[int64][]repository.PlayerNameMatch
	err     error
	calls   int
}

func (f *fakeNames) FindAllByDisplayName(_ context.Context, guild int64, name string) ([]repository.PlayerNameMatch, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	var out []repository.PlayerNameMatch
	for _, m := range f.byGuild[guild] {
		if strings.EqualFold(m.DisplayName, name) {
			out = append(out, m)
		}
	}
	return out, nil
}

func choiceCommand(guild, user string, perms int64) *discordgo.InteractionCreate {
	return &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{Type: discordgo.InteractionApplicationCommand, GuildID: guild,
		Member: &discordgo.Member{User: &discordgo.User{ID: user}, Permissions: perms}}}
}

func TestResolveNamedPlayer(t *testing.T) {
	seen := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	names := &fakeNames{byGuild: map[int64][]repository.PlayerNameMatch{
		1: {{ID: 10, DisplayName: "Solo"}, {ID: 11, DisplayName: "Twin", LastSeenAt: &seen, LinkedDiscordUserID: "555"}, {ID: 12, DisplayName: "twin"}},
		2: {{ID: 20, DisplayName: "Twin"}},
	}}
	for n := range 26 {
		names.byGuild[3] = append(names.byGuild[3], repository.PlayerNameMatch{ID: int64(100 + n), DisplayName: "Crowd"})
	}
	ran := []int64{}
	run := func(_ context.Context, id int64) string { ran = append(ran, id); return fmt.Sprintf("done %d", id) }
	admin := choiceCommand("g1", "admin", discordgo.PermissionManageServer)
	ctx := context.Background()

	if got := resolveNamedPlayer(ctx, names, NewPlayerChoices(), admin, 1, " Solo ", "x", true, run); got.PlayerID != 10 || got.Menu != nil || got.Refusal != "" {
		t.Fatalf("one match: %+v", got)
	}
	if got := resolveNamedPlayer(ctx, names, NewPlayerChoices(), admin, 2, "Twin", "x", true, run); got.PlayerID != 20 {
		t.Fatalf("the same name is unique in another guild: %+v", got)
	}
	for _, name := range []string{"Nobody", "", "   "} {
		if got := resolveNamedPlayer(ctx, names, NewPlayerChoices(), admin, 1, name, "x", true, run); got.Refusal != ReplyPlayerNotFound {
			t.Fatalf("%q: %+v", name, got)
		}
	}
	if got := resolveNamedPlayer(ctx, names, NewPlayerChoices(), admin, 3, "Crowd", "x", true, run); got.PlayerID != 0 || got.Menu != nil || !strings.Contains(got.Refusal, "Nothing was changed") {
		t.Fatalf("more matches than a menu holds must be refused: %+v", got)
	}
	if got := resolveNamedPlayer(ctx, &fakeNames{err: errors.New("down")}, NewPlayerChoices(), admin, 1, "Twin", "x", true, run); got.Refusal == "" || got.Refusal == ReplyPlayerNotFound {
		t.Fatalf("a failed lookup is not 'player not found': %+v", got)
	}
	if got := resolveNamedPlayer(ctx, nil, NewPlayerChoices(), admin, 1, "Twin", "x", true, run); got.Refusal != ReplyPlayerNotFound {
		t.Fatalf("no lookup: %+v", got)
	}

	// Several matches with no menu store (a handler that was not wired): refused, nothing runs.
	got := resolveNamedPlayer(ctx, names, nil, admin, 1, "Twin", "x", true, run)
	if got.PlayerID != 0 || got.Menu == nil || len(got.Menu.Components) != 0 || !strings.Contains(got.Menu.Content, "Nothing was changed") {
		t.Fatalf("without a menu store: %+v", got)
	}

	// Several matches: a menu, and the action only after a valid pick.
	choices := NewPlayerChoices()
	got = resolveNamedPlayer(ctx, names, choices, admin, 1, "Twin", "credit **5 pts**", true, run)
	if got.PlayerID != 0 || got.Refusal != "" || got.Menu == nil || len(ran) != 0 {
		t.Fatalf("several matches: %+v, ran %v", got, ran)
	}
	menu := got.Menu.Components[0].(discordgo.ActionsRow).Components[0].(discordgo.SelectMenu)
	if len(menu.Options) != 2 || menu.Options[0].Value != "11" || menu.Options[1].Value != "12" || *menu.MinValues != 1 || menu.MaxValues != 1 {
		t.Fatalf("menu: %+v", menu)
	}
	if !strings.Contains(got.Menu.Content, "2 players are named Twin") || !strings.Contains(got.Menu.Content, "<@555>") || !strings.Contains(menu.Options[0].Description, "linked to a member") {
		t.Fatalf("the menu must say who is who:\n%s\n%+v", got.Menu.Content, menu.Options)
	}
	pick := &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{Type: discordgo.InteractionMessageComponent, GuildID: "g1",
		Member: &discordgo.Member{User: &discordgo.User{ID: "admin"}, Permissions: discordgo.PermissionManageServer},
		Data:   discordgo.MessageComponentInteractionData{CustomID: menu.CustomID, Values: []string{"12"}}}}
	if text, finished := choices.choose(ctx, pick); text != "done 12" || !finished || len(ran) != 1 || ran[0] != 12 {
		t.Fatalf("the pick: %q %v, ran %v", text, finished, ran)
	}
	if text, _ := choices.choose(ctx, pick); text != playerChoiceExpiredText || len(ran) != 1 {
		t.Fatalf("the same pick again: %q, ran %v", text, ran)
	}
	if st := choices.Stats(); st != (PlayerChoiceStats{Asked: 1, Completed: 1, Refused: 1}) {
		t.Fatalf("stats %+v", st)
	}
}

func TestPlayerChoicesAreBoundedAndRouted(t *testing.T) {
	c := NewPlayerChoices()
	options := []choiceOption{{ID: 1, Label: "a", Line: "a"}, {ID: 2, Label: "b", Line: "b"}}
	ok := func(context.Context, int64) (bool, error) { return true, nil }
	run := func(context.Context, int64) string { return "ran" }
	for n := 0; n < playerChoicePending+50; n++ {
		c.ask(choiceCommand("g", fmt.Sprintf("u%d", n), 0), "p", options, false, ok, run)
	}
	if len(c.pending) != playerChoicePending {
		t.Fatalf("%d pending menus, want the bound %d", len(c.pending), playerChoicePending)
	}
	// Expired menus are dropped when the next one is asked.
	c.now = func() time.Time { return time.Now().Add(playerChoiceTTL + time.Minute) }
	c.ask(choiceCommand("g", "late", 0), "p", options, false, ok, run)
	if len(c.pending) != 1 {
		t.Fatalf("%d pending menus after the others expired, want 1", len(c.pending))
	}
	// One option, or more than a menu holds, is never a menu.
	if d := c.ask(choiceCommand("g", "u", 0), "p", options[:1], false, ok, run); len(d.Components) != 0 {
		t.Fatal("a single option must not open a menu")
	}
	// A member-less interaction (a DM) cannot own a menu.
	if d := c.ask(&discordgo.InteractionCreate{Interaction: &discordgo.Interaction{GuildID: "g"}}, "p", options, false, ok, run); len(d.Components) != 0 {
		t.Fatal("an interaction without a member must not open a menu")
	}

	routes := newInteractionRouter(newInteractionTimer())
	c.Register(routes)
	found := false
	for _, r := range routes.Routes() {
		if r.Match == PlayerChoicePrefix && r.Prefix && r.Ack == AckUpdate {
			found = true
		}
	}
	if !found {
		t.Fatalf("the menu is not routed: %+v", routes.Routes())
	}
}

func TestFindEntriesByNameReturnsEveryEntryWithTheName(t *testing.T) {
	tr := &tournament.Tournament{Entries: []*tournament.Entry{
		{ID: 1, Players: []tournament.EntryPlayer{{Name: "Alpha"}, {Name: "alpha"}}}, // a team with the name twice is one entry
		{ID: 2, Players: []tournament.EntryPlayer{{Name: "Bravo"}}},
		{ID: 3, Players: []tournament.EntryPlayer{{Name: " ALPHA "}}},
	}}
	got := findEntriesByName(tr, "alpha")
	if len(got) != 2 || got[0].ID != 1 || got[1].ID != 3 {
		t.Fatalf("entries named alpha: %+v", got)
	}
	if e := findEntryByName(tr, "bravo"); e == nil || e.ID != 2 {
		t.Fatal("a unique name still resolves")
	}
	if findEntriesByName(tr, "") != nil || findEntriesByName(tr, "nobody") != nil {
		t.Fatal("no name and an unknown name match nothing")
	}
}
