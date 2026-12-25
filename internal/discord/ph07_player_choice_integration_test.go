//go:build integration

package discord

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yourname/dayz-killfeed/internal/bounties"
	"github.com/yourname/dayz-killfeed/internal/economy"
	"github.com/yourname/dayz-killfeed/internal/linking"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// PH07: a command that names a player and then does something that cannot be undone must not
// choose among players who share the name. These tests run the real handlers' decision code over
// the real repositories and ledger; no Discord session is involved (the reply data is inspected).

const ph07Admin = discordgo.PermissionManageServer

// ph07World is two Discord servers ("guilds"). The first has two players named Dupe (a rename
// took a name another player row still carries) and one named Solo; the second has one of each.
type ph07World struct {
	t       *testing.T
	pool    *pgxpool.Pool
	players *repository.PlayerRepository
	econ    *economy.Service
	choices *PlayerChoices
	eco     *EconomyCommandHandler
	bounty  *BountyCommandHandler

	guildA, guildB      string // discord ids
	rowA, rowB          int64
	dupeOld, dupeNew    int64 // guild A, "Dupe": seen earlier / seen later
	soloA, dupeB, soloB int64
	dupeName, soloName  string
	privateIDs          []string // game account ids: must never appear in a reply
}

func newPH07World(t *testing.T) *ph07World {
	t.Helper()
	db := crashDB(t)
	ctx := context.Background()
	w := &ph07World{t: t, pool: db.Pool, players: repository.NewPlayerRepository(db.Pool), choices: NewPlayerChoices()}
	n := time.Now().UnixNano()
	w.guildA, w.guildB = fmt.Sprintf("ph07-a-%d", n), fmt.Sprintf("ph07-b-%d", n)
	w.dupeName, w.soloName = fmt.Sprintf("Dupe%d", n%1_000_000), fmt.Sprintf("Solo%d", n%1_000_000)
	guilds := repository.NewGuildRepository(db.Pool)
	var err error
	if w.rowA, err = guilds.UpsertGuild(ctx, repository.GuildRecord{DiscordGuildID: w.guildA}); err != nil {
		t.Fatal(err)
	}
	if w.rowB, err = guilds.UpsertGuild(ctx, repository.GuildRecord{DiscordGuildID: w.guildB}); err != nil {
		t.Fatal(err)
	}
	seen := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	player := func(guild int64, name string, at time.Time) int64 {
		t.Helper()
		gameID := fmt.Sprintf("PRIVATE-GAME-ID-%d-%d", n, len(w.privateIDs))
		w.privateIDs = append(w.privateIDs, gameID)
		id, err := w.players.UpsertPlayer(ctx, guild, gameID, name, at)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	w.dupeOld = player(w.rowA, w.dupeName, seen)
	w.dupeNew = player(w.rowA, strings.ToUpper(w.dupeName), seen.Add(time.Hour)) // the name match ignores case
	w.soloA = player(w.rowA, w.soloName, seen)
	w.dupeB = player(w.rowB, w.dupeName, seen.Add(2*time.Hour))
	w.soloB = player(w.rowB, w.soloName, seen)

	w.econ = economy.NewService(repository.NewEconomyRepository(db.Pool), nil)
	w.eco = NewEconomyCommandHandler(w.econ, w.players, guilds, fakeLinks{})
	w.eco.SetPlayerChoices(w.choices)
	bountyRepo := repository.NewBountyRepository(db.Pool)
	w.bounty = NewBountyCommandHandler(bountyRepo, bounties.NewService(bountyRepo, nil), w.players, guilds)
	w.bounty.SetPlayerChoices(w.choices)
	return w
}

func ph07Str(name, v string) *discordgo.ApplicationCommandInteractionDataOption {
	return &discordgo.ApplicationCommandInteractionDataOption{Name: name, Type: discordgo.ApplicationCommandOptionString, Value: v}
}

func ph07Int(name string, v int64) *discordgo.ApplicationCommandInteractionDataOption {
	return &discordgo.ApplicationCommandInteractionDataOption{Name: name, Type: discordgo.ApplicationCommandOptionInteger, Value: float64(v)}
}

func ph07Sub(name string, opts ...*discordgo.ApplicationCommandInteractionDataOption) *discordgo.ApplicationCommandInteractionDataOption {
	return &discordgo.ApplicationCommandInteractionDataOption{Name: name, Type: discordgo.ApplicationCommandOptionSubCommand, Options: opts}
}

// ph07Command is a slash command interaction from a member of a guild.
func ph07Command(guild, user string, perms int64) *discordgo.InteractionCreate {
	return &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{Type: discordgo.InteractionApplicationCommand, GuildID: guild,
		Member: &discordgo.Member{User: &discordgo.User{ID: user}, Permissions: perms}}}
}

// ph07Pick is the select-menu interaction: member user picks value on the menu with customID.
func ph07Pick(guild, user string, perms int64, customID string, value int64) *discordgo.InteractionCreate {
	return &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{Type: discordgo.InteractionMessageComponent, GuildID: guild,
		Member: &discordgo.Member{User: &discordgo.User{ID: user}, Permissions: perms},
		Data:   discordgo.MessageComponentInteractionData{CustomID: customID, ComponentType: discordgo.SelectMenuComponent, Values: []string{strconv.FormatInt(value, 10)}}}}
}

// ph07Menu returns the menu of a reply: its custom id and the option values. ok is false when
// the reply has no menu.
func ph07Menu(t *testing.T, data *discordgo.InteractionResponseData) (customID string, values []int64, ok bool) {
	t.Helper()
	if data == nil || len(data.Components) == 0 {
		return "", nil, false
	}
	row, isRow := data.Components[0].(discordgo.ActionsRow)
	if !isRow || len(row.Components) != 1 {
		t.Fatalf("unexpected components: %#v", data.Components)
	}
	menu, isMenu := row.Components[0].(discordgo.SelectMenu)
	if !isMenu || !strings.HasPrefix(menu.CustomID, PlayerChoicePrefix) {
		t.Fatalf("unexpected component: %#v", row.Components[0])
	}
	for _, o := range menu.Options {
		v, err := strconv.ParseInt(o.Value, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		values = append(values, v)
	}
	return menu.CustomID, values, true
}

func (w *ph07World) balance(guild, player int64) int64 {
	w.t.Helper()
	b, err := w.econ.Balance(context.Background(), guild, player)
	if err != nil {
		w.t.Fatal(err)
	}
	return b
}

// ledger is how many ledger rows the two guilds have: any write at all shows here.
func (w *ph07World) ledger() int {
	w.t.Helper()
	var n int
	if err := w.pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM point_transactions WHERE guild_id IN ($1,$2)`, w.rowA, w.rowB).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

// untouched fails unless nobody has a balance and the ledger is empty.
func (w *ph07World) untouched(what string) {
	w.t.Helper()
	for name, p := range map[string][2]int64{"A/Dupe(old)": {w.rowA, w.dupeOld}, "A/Dupe(new)": {w.rowA, w.dupeNew}, "A/Solo": {w.rowA, w.soloA}, "B/Dupe": {w.rowB, w.dupeB}, "B/Solo": {w.rowB, w.soloB}} {
		if b := w.balance(p[0], p[1]); b != 0 {
			w.t.Fatalf("%s: %s has %d points; nothing may have changed", what, name, b)
		}
	}
	if n := w.ledger(); n != 0 {
		w.t.Fatalf("%s: %d ledger rows; nothing may have been written", what, n)
	}
}

func (w *ph07World) noPrivateIDs(text string) {
	w.t.Helper()
	for _, id := range w.privateIDs {
		if strings.Contains(text, id) {
			w.t.Fatalf("the reply shows a game account id:\n%s", text)
		}
	}
}

// credit runs /economy credit for the shared name in guild A and returns the reply.
func (w *ph07World) credit(user string, amount int64) *discordgo.InteractionResponseData {
	return w.eco.reply(context.Background(), ph07Command(w.guildA, user, ph07Admin), w.rowA,
		ph07Sub("credit", ph07Str("player", w.dupeName), ph07Int("amount", amount), ph07Str("reason", "ph07")))
}

func TestPH07UniqueNameActsAtOnceAndOnlyInItsGuildPostgres(t *testing.T) {
	w := newPH07World(t)
	reply := w.eco.reply(context.Background(), ph07Command(w.guildA, "admin-1", ph07Admin), w.rowA,
		ph07Sub("credit", ph07Str("player", w.soloName), ph07Int("amount", 100)))
	if _, _, menu := ph07Menu(t, reply); menu || !strings.HasPrefix(reply.Content, "Credited **100 pts**") {
		t.Fatalf("a name one player carries must be credited at once, got %q (menu %v)", reply.Content, menu)
	}
	if a, b := w.balance(w.rowA, w.soloA), w.balance(w.rowB, w.soloB); a != 100 || b != 0 {
		t.Fatalf("balances: this guild's Solo %d (want 100), the other guild's Solo %d (want 0)", a, b)
	}
	if w.ledger() != 1 || w.choices.Stats().Asked != 0 {
		t.Fatalf("ledger rows %d (want 1), menus %d (want 0)", w.ledger(), w.choices.Stats().Asked)
	}
	// The other guild's Dupe is alone there: the same name is unique in that guild.
	reply = w.eco.reply(context.Background(), ph07Command(w.guildB, "admin-b", ph07Admin), w.rowB,
		ph07Sub("credit", ph07Str("player", w.dupeName), ph07Int("amount", 7)))
	if _, _, menu := ph07Menu(t, reply); menu || w.balance(w.rowB, w.dupeB) != 7 || w.balance(w.rowA, w.dupeOld)+w.balance(w.rowA, w.dupeNew) != 0 {
		t.Fatalf("the other guild's only Dupe must be credited at once and nobody else: %q", reply.Content)
	}
	// Unknown and non-admin answers are unchanged.
	reply = w.eco.reply(context.Background(), ph07Command(w.guildA, "admin-1", ph07Admin), w.rowA, ph07Sub("credit", ph07Str("player", "nobody-by-this-name"), ph07Int("amount", 5)))
	if reply.Content != ReplyPlayerNotFound {
		t.Fatalf("unknown player: %q", reply.Content)
	}
	reply = w.eco.reply(context.Background(), ph07Command(w.guildA, "member-1", 0), w.rowA, ph07Sub("credit", ph07Str("player", w.dupeName), ph07Int("amount", 5)))
	if reply.Content != ReplyNeedsManageServer || w.choices.Stats().Asked != 0 {
		t.Fatalf("a non-admin must be refused before any lookup: %q", reply.Content)
	}
}

func TestPH07SharedNameChangesNothingUntilOnePlayerIsChosenPostgres(t *testing.T) {
	w := newPH07World(t)
	ctx := context.Background()
	reply := w.credit("admin-1", 500)
	customID, values, ok := ph07Menu(t, reply)
	if !ok {
		t.Fatalf("a shared name must answer with a menu, got %q", reply.Content)
	}
	w.untouched("after the command")
	if len(values) != 2 || values[0] != w.dupeNew || values[1] != w.dupeOld {
		t.Fatalf("the menu must offer this guild's two players, most recently seen first: got %v, want [%d %d] (the other guild's is %d)", values, w.dupeNew, w.dupeOld, w.dupeB)
	}
	w.noPrivateIDs(reply.Content + fmt.Sprintf("%#v", reply.Components))
	if !strings.Contains(reply.Content, "Nothing was changed") || reply.AllowedMentions == nil {
		t.Fatalf("the menu must say nothing changed and ping no one:\n%s", reply.Content)
	}

	// Somebody else, or the same member from another Discord server: refused, the menu stays.
	if text, finished := w.choices.choose(ctx, ph07Pick(w.guildA, "admin-2", ph07Admin, customID, w.dupeOld)); text != playerChoiceForeignText || finished {
		t.Fatalf("another member's pick: %q finished=%v", text, finished)
	}
	if text, finished := w.choices.choose(ctx, ph07Pick(w.guildB, "admin-1", ph07Admin, customID, w.dupeOld)); text != playerChoiceForeignText || finished {
		t.Fatalf("a pick from another guild: %q finished=%v", text, finished)
	}
	w.untouched("after foreign picks")

	// The right member picks the earlier-seen player: the one the old code would NOT have chosen.
	text, finished := w.choices.choose(ctx, ph07Pick(w.guildA, "admin-1", ph07Admin, customID, w.dupeOld))
	if !finished || !strings.HasPrefix(text, "Credited **500 pts**") {
		t.Fatalf("the pick: %q", text)
	}
	if got := [3]int64{w.balance(w.rowA, w.dupeOld), w.balance(w.rowA, w.dupeNew), w.balance(w.rowB, w.dupeB)}; got != [3]int64{500, 0, 0} {
		t.Fatalf("balances [picked, same name, other guild] = %v, want [500 0 0]", got)
	}
	var actor string
	if err := w.pool.QueryRow(ctx, `SELECT created_by FROM point_transactions WHERE guild_id=$1 AND player_id=$2`, w.rowA, w.dupeOld).Scan(&actor); err != nil || actor != "admin-1" {
		t.Fatalf("the ledger row names %q as the admin (err %v), want admin-1", actor, err)
	}

	// The same submission again (double click, retried interaction): the menu is spent.
	for range 3 {
		if text, _ := w.choices.choose(ctx, ph07Pick(w.guildA, "admin-1", ph07Admin, customID, w.dupeOld)); text != playerChoiceExpiredText {
			t.Fatalf("a second submission: %q", text)
		}
	}
	if w.ledger() != 1 || w.balance(w.rowA, w.dupeOld) != 500 {
		t.Fatalf("after repeated submissions: %d ledger rows, balance %d; want 1 and 500", w.ledger(), w.balance(w.rowA, w.dupeOld))
	}
}

func TestPH07ConcurrentIdenticalPicksActOncePostgres(t *testing.T) {
	w := newPH07World(t)
	customID, _, ok := ph07Menu(t, w.credit("admin-1", 40))
	if !ok {
		t.Fatal("no menu")
	}
	var wg sync.WaitGroup
	results := make([]string, 16)
	for n := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[n], _ = w.choices.choose(context.Background(), ph07Pick(w.guildA, "admin-1", ph07Admin, customID, w.dupeNew))
		}()
	}
	wg.Wait()
	done := 0
	for _, r := range results {
		switch {
		case strings.HasPrefix(r, "Credited"):
			done++
		case r != playerChoiceExpiredText:
			t.Fatalf("unexpected answer %q", r)
		}
	}
	if done != 1 || w.ledger() != 1 || w.balance(w.rowA, w.dupeNew) != 40 {
		t.Fatalf("%d of 16 identical picks acted, %d ledger rows, balance %d; want 1, 1, 40", done, w.ledger(), w.balance(w.rowA, w.dupeNew))
	}
}

func TestPH07StaleMenusChangeNothingPostgres(t *testing.T) {
	ctx := context.Background()
	menu := func(t *testing.T) (*ph07World, string) {
		t.Helper()
		w := newPH07World(t)
		customID, _, ok := ph07Menu(t, w.credit("admin-1", 300))
		if !ok {
			t.Fatal("no menu")
		}
		return w, customID
	}
	t.Run("the picked player was renamed after the menu was shown", func(t *testing.T) {
		w, customID := menu(t)
		if _, err := w.pool.Exec(ctx, `UPDATE players SET display_name='Renamed' || id WHERE id=$1`, w.dupeNew); err != nil {
			t.Fatal(err)
		}
		if text, finished := w.choices.choose(ctx, ph07Pick(w.guildA, "admin-1", ph07Admin, customID, w.dupeNew)); text != playerChoiceStaleText || !finished {
			t.Fatalf("got %q", text)
		}
		w.untouched("renamed target")
		// The menu is spent even though nothing happened: the admin runs the command again, and
		// now the name is unique.
		if text, _ := w.choices.choose(ctx, ph07Pick(w.guildA, "admin-1", ph07Admin, customID, w.dupeOld)); text != playerChoiceExpiredText {
			t.Fatalf("the spent menu: %q", text)
		}
		again := w.credit("admin-1", 300)
		if _, _, isMenu := ph07Menu(t, again); isMenu || w.balance(w.rowA, w.dupeOld) != 300 || w.balance(w.rowA, w.dupeNew) != 0 {
			t.Fatalf("after the rename the name is unique: %q", again.Content)
		}
	})
	t.Run("the member lost the permission after the menu was shown", func(t *testing.T) {
		w, customID := menu(t)
		if text, finished := w.choices.choose(ctx, ph07Pick(w.guildA, "admin-1", 0, customID, w.dupeNew)); text != playerChoiceNoAccessText || !finished {
			t.Fatalf("got %q", text)
		}
		w.untouched("lost access")
		if text, _ := w.choices.choose(ctx, ph07Pick(w.guildA, "admin-1", ph07Admin, customID, w.dupeNew)); text != playerChoiceExpiredText {
			t.Fatalf("the refused menu must be spent: %q", text)
		}
		w.untouched("lost access, then regained")
	})
	t.Run("the menu is older than its lifetime", func(t *testing.T) {
		w, customID := menu(t)
		w.choices.now = func() time.Time { return time.Now().Add(playerChoiceTTL + time.Second) }
		if text, _ := w.choices.choose(ctx, ph07Pick(w.guildA, "admin-1", ph07Admin, customID, w.dupeNew)); text != playerChoiceExpiredText {
			t.Fatalf("got %q", text)
		}
		w.untouched("expired menu")
	})
	t.Run("the bot restarted after the menu was shown", func(t *testing.T) {
		w, customID := menu(t)
		restarted := NewPlayerChoices() // a new process has no pending menus
		if text, _ := restarted.choose(ctx, ph07Pick(w.guildA, "admin-1", ph07Admin, customID, w.dupeNew)); text != playerChoiceExpiredText {
			t.Fatalf("got %q", text)
		}
		w.untouched("menu from before a restart")
	})
	t.Run("a value the menu did not offer", func(t *testing.T) {
		w, customID := menu(t)
		for _, forged := range []int64{w.dupeB, w.soloA, 0, -1} { // another guild's player, another name, nonsense
			customID2, _, _ := ph07Menu(t, w.credit("admin-1", 300))
			if text, _ := w.choices.choose(ctx, ph07Pick(w.guildA, "admin-1", ph07Admin, customID2, forged)); text != playerChoiceNotOfferedTxt {
				t.Fatalf("forged value %d: %q", forged, text)
			}
		}
		w.untouched("forged values")
		_ = customID
	})
	t.Run("an unknown menu id", func(t *testing.T) {
		w, _ := menu(t)
		if text, _ := w.choices.choose(ctx, ph07Pick(w.guildA, "admin-1", ph07Admin, PlayerChoicePrefix+"not-a-token", w.dupeNew)); text != playerChoiceExpiredText {
			t.Fatalf("got %q", text)
		}
		w.untouched("unknown menu")
	})
}

func TestPH07DebitAndRefusedAmountsPostgres(t *testing.T) {
	w := newPH07World(t)
	ctx := context.Background()
	// Fund the later-seen Dupe through a menu, then debit the same player through another.
	customID, _, _ := ph07Menu(t, w.credit("admin-1", 900))
	if text, _ := w.choices.choose(ctx, ph07Pick(w.guildA, "admin-1", ph07Admin, customID, w.dupeNew)); !strings.HasPrefix(text, "Credited") {
		t.Fatal(text)
	}
	debit := func(amount int64) *discordgo.InteractionResponseData {
		return w.eco.reply(ctx, ph07Command(w.guildA, "admin-1", ph07Admin), w.rowA, ph07Sub("debit", ph07Str("player", w.dupeName), ph07Int("amount", amount)))
	}
	reply := debit(400)
	customID, _, ok := ph07Menu(t, reply)
	if !ok || w.balance(w.rowA, w.dupeNew) != 900 {
		t.Fatalf("a debit on a shared name must wait for the pick: %q, balance %d", reply.Content, w.balance(w.rowA, w.dupeNew))
	}
	// Picking the player with no points debits nobody.
	if text, _ := w.choices.choose(ctx, ph07Pick(w.guildA, "admin-1", ph07Admin, customID, w.dupeOld)); !strings.HasPrefix(text, "Insufficient balance") {
		t.Fatalf("debit of the empty account: %q", text)
	}
	if got := [2]int64{w.balance(w.rowA, w.dupeOld), w.balance(w.rowA, w.dupeNew)}; got != [2]int64{0, 900} {
		t.Fatalf("balances %v, want [0 900]", got)
	}
	customID, _, _ = ph07Menu(t, debit(400))
	if text, _ := w.choices.choose(ctx, ph07Pick(w.guildA, "admin-1", ph07Admin, customID, w.dupeNew)); !strings.HasPrefix(text, "Debited **400 pts**") {
		t.Fatal(text)
	}
	if w.balance(w.rowA, w.dupeNew) != 500 || w.ledger() != 2 {
		t.Fatalf("balance %d, ledger rows %d; want 500 and 2", w.balance(w.rowA, w.dupeNew), w.ledger())
	}
	// An amount the command refuses opens no menu.
	asked := w.choices.Stats().Asked
	for _, amount := range []int64{0, -5, economy.MaxAdminAmount + 1} {
		if _, _, isMenu := ph07Menu(t, debit(amount)); isMenu {
			t.Fatalf("amount %d must be refused without a menu", amount)
		}
	}
	if w.choices.Stats().Asked != asked {
		t.Fatal("a refused amount opened a menu")
	}
	// A read is not held back, and says the name is shared.
	text := w.eco.dispatch(ctx, ph07Command(w.guildA, "admin-1", ph07Admin), w.rowA, ph07Sub("balance", ph07Str("player", w.dupeName)))
	if !strings.Contains(text, "500 pts") || !strings.Contains(text, "Shared name") {
		t.Fatalf("the admin's balance read of a shared name:\n%s", text)
	}
}

func TestPH07BountyOnASharedNamePostgres(t *testing.T) {
	w := newPH07World(t)
	ctx := context.Background()
	bountiesOn := func(player int64) int {
		t.Helper()
		var n int
		if err := w.pool.QueryRow(ctx, `SELECT COUNT(*) FROM bounties WHERE guild_id=$1 AND target_player_id=$2`, w.rowA, player).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	create := func(name string, points int64, duration string) *discordgo.InteractionResponseData {
		return w.bounty.create(ctx, ph07Command(w.guildA, "admin-1", ph07Admin), w.rowA,
			ph07Sub("create", ph07Str("player", name), ph07Int("points", points), ph07Str("duration", duration)))
	}
	reply := create(w.dupeName, 250, "2h")
	customID, values, ok := ph07Menu(t, reply)
	if !ok || len(values) != 2 || bountiesOn(w.dupeOld)+bountiesOn(w.dupeNew) != 0 {
		t.Fatalf("a bounty on a shared name must wait for the pick: %q", reply.Content)
	}
	w.noPrivateIDs(reply.Content)
	if text, _ := w.choices.choose(ctx, ph07Pick(w.guildA, "admin-1", ph07Admin, customID, w.dupeOld)); !strings.HasPrefix(text, "🎯 Bounty created for 250 Champion Points") {
		t.Fatal(text)
	}
	if text, _ := w.choices.choose(ctx, ph07Pick(w.guildA, "admin-1", ph07Admin, customID, w.dupeOld)); text != playerChoiceExpiredText {
		t.Fatal(text)
	}
	if a, b := bountiesOn(w.dupeOld), bountiesOn(w.dupeNew); a != 1 || b != 0 {
		t.Fatalf("bounties: picked player %d (want 1), the other player of that name %d (want 0)", a, b)
	}
	// Unchanged: a unique name places at once; bad input is refused; an unknown player is reported first.
	if r := create(w.soloName, 100, "1h"); !strings.HasPrefix(r.Content, "🎯 Bounty created") || bountiesOn(w.soloA) != 1 {
		t.Fatalf("unique name: %q", r.Content)
	}
	asked := w.choices.Stats().Asked
	if r := create(w.dupeName, 0, "1h"); r.Content != "Use positive points and a valid duration." {
		t.Fatalf("zero points: %q", r.Content)
	}
	if r := create(w.dupeName, 10, "soon"); r.Content != "Use positive points and a valid duration." {
		t.Fatalf("bad duration: %q", r.Content)
	}
	if r := create("nobody-by-this-name", 0, "soon"); r.Content != ReplyPlayerNotFound {
		t.Fatalf("unknown player with bad input: %q", r.Content)
	}
	if w.choices.Stats().Asked != asked {
		t.Fatal("refused input opened a menu")
	}
}

// ph07Links is two pending /link requests in one guild whose players carry the same name, and
// one pending request for the same name in another guild.
type ph07Links struct {
	*ph07World
	svc   *linking.LinkVerificationService
	admin *AdminCommandHandler
}

func newPH07Links(t *testing.T) *ph07Links {
	w := newPH07World(t)
	repo := repository.NewLinkRepository(w.pool)
	l := &ph07Links{ph07World: w, svc: linking.NewService(repo, repo)}
	l.admin = &AdminCommandHandler{links: l.svc, choices: w.choices}
	for _, p := range []struct {
		guild, player int64
		member        string
	}{{w.rowA, w.dupeOld, "member-old"}, {w.rowA, w.dupeNew, "member-new"}, {w.rowB, w.dupeB, "member-b"}} {
		if _, err := w.pool.Exec(context.Background(), `INSERT INTO player_links(guild_id, player_id, discord_user_id, status, requested_username) VALUES($1,$2,$3,$4,$5)`,
			p.guild, p.player, p.member, linking.StatusPending, w.dupeName); err != nil {
			t.Fatal(err)
		}
	}
	return l
}

func (l *ph07Links) status(guild int64, member string) string {
	l.t.Helper()
	var s string
	if err := l.pool.QueryRow(context.Background(), `SELECT status FROM player_links WHERE guild_id=$1 AND discord_user_id=$2`, guild, member).Scan(&s); err != nil {
		l.t.Fatal(err)
	}
	return s
}

func (l *ph07Links) allPending(what string) {
	l.t.Helper()
	for _, m := range []struct {
		guild  int64
		member string
	}{{l.rowA, "member-old"}, {l.rowA, "member-new"}, {l.rowB, "member-b"}} {
		if s := l.status(m.guild, m.member); s != linking.StatusPending {
			l.t.Fatalf("%s: %s is %s; nothing may have been verified", what, m.member, s)
		}
	}
}

func TestPH07VerifyLinkOnASharedNamePostgres(t *testing.T) {
	ctx := context.Background()
	t.Run("the name alone approves nobody", func(t *testing.T) {
		l := newPH07Links(t)
		if who, err := l.svc.ApproveManually(ctx, l.rowA, l.dupeName); !errors.Is(err, linking.ErrAmbiguousPlayer) || who != "" {
			t.Fatalf("ApproveManually = %q, %v; want ErrAmbiguousPlayer", who, err)
		}
		l.allPending("after the ambiguous approval")
		// The other guild has one request for that name: unchanged, it is approved.
		if who, err := l.svc.ApproveManually(ctx, l.rowB, l.dupeName); err != nil || who != "member-b" {
			t.Fatalf("the other guild's single request: %q, %v", who, err)
		}
		if l.status(l.rowA, "member-old") != linking.StatusPending || l.status(l.rowA, "member-new") != linking.StatusPending {
			t.Fatal("approving in one guild touched the other")
		}
	})
	t.Run("the admin picks one request", func(t *testing.T) {
		l := newPH07Links(t)
		admin := ph07Command(l.guildA, "admin-1", ph07Admin)
		reply := l.admin.choosePendingLink(ctx, admin, l.rowA, l.dupeName)
		customID, values, ok := ph07Menu(t, reply)
		if !ok || len(values) != 2 {
			t.Fatalf("want a menu of the two requests, got %q", reply.Content)
		}
		l.noPrivateIDs(reply.Content)
		if strings.Contains(reply.Content, "member-b") {
			t.Fatalf("the menu shows another guild's request:\n%s", reply.Content)
		}
		l.allPending("after the menu")
		if text, _ := l.choices.choose(ctx, ph07Pick(l.guildA, "admin-1", ph07Admin, customID, l.dupeOld)); !strings.Contains(text, "<@member-old>") || !strings.HasPrefix(text, "✅") {
			t.Fatal(text)
		}
		if got := [3]string{l.status(l.rowA, "member-old"), l.status(l.rowA, "member-new"), l.status(l.rowB, "member-b")}; got != [3]string{linking.StatusVerified, linking.StatusPending, linking.StatusPending} {
			t.Fatalf("link states %v", got)
		}
		if text, _ := l.choices.choose(ctx, ph07Pick(l.guildA, "admin-1", ph07Admin, customID, l.dupeNew)); text != playerChoiceExpiredText || l.status(l.rowA, "member-new") != linking.StatusPending {
			t.Fatalf("a second submission picking the other request: %q", text)
		}
	})
	t.Run("the picked request was withdrawn after the menu was shown", func(t *testing.T) {
		l := newPH07Links(t)
		customID, _, _ := ph07Menu(t, l.admin.choosePendingLink(ctx, ph07Command(l.guildA, "admin-1", ph07Admin), l.rowA, l.dupeName))
		if _, err := l.pool.Exec(ctx, `UPDATE player_links SET status=$3 WHERE guild_id=$1 AND discord_user_id=$2`, l.rowA, "member-new", linking.StatusUnlinked); err != nil {
			t.Fatal(err)
		}
		if text, _ := l.choices.choose(ctx, ph07Pick(l.guildA, "admin-1", ph07Admin, customID, l.dupeNew)); text != playerChoiceStaleText {
			t.Fatal(text)
		}
		if l.status(l.rowA, "member-new") != linking.StatusUnlinked || l.status(l.rowA, "member-old") != linking.StatusPending {
			t.Fatal("a withdrawn request was verified, or the other one was")
		}
	})
	t.Run("the picked request now belongs to another member", func(t *testing.T) {
		l := newPH07Links(t)
		customID, _, _ := ph07Menu(t, l.admin.choosePendingLink(ctx, ph07Command(l.guildA, "admin-1", ph07Admin), l.rowA, l.dupeName))
		if _, err := l.pool.Exec(ctx, `UPDATE player_links SET discord_user_id='member-other' WHERE guild_id=$1 AND discord_user_id='member-new'`, l.rowA); err != nil {
			t.Fatal(err)
		}
		if text, _ := l.choices.choose(ctx, ph07Pick(l.guildA, "admin-1", ph07Admin, customID, l.dupeNew)); text != playerChoiceStaleText {
			t.Fatal(text)
		}
		if l.status(l.rowA, "member-other") != linking.StatusPending {
			t.Fatal("the request of a member the admin never saw was verified")
		}
	})
	t.Run("approving an exact request checks it again", func(t *testing.T) {
		l := newPH07Links(t)
		for _, wrong := range []struct {
			member string
			player int64
		}{{"member-old", l.dupeNew}, {"member-b", l.dupeB}, {"nobody", l.dupeOld}} { // wrong player, another guild's member, unknown member
			if err := l.svc.ApprovePending(ctx, l.rowA, wrong.member, wrong.player); !errors.Is(err, linking.ErrPlayerNotFound) {
				t.Fatalf("ApprovePending(%s, %d) = %v, want ErrPlayerNotFound", wrong.member, wrong.player, err)
			}
		}
		l.allPending("after refused exact approvals")
	})
}

// TestPH07LookupsThatPickOneSilentlyPostgres pins what the commands did before this change, with
// the lookups they called (which still exist, for reads): given a shared name each returns one
// player with no error and no sign that there were others. /economy credit and debit, /bounty
// create and /admin verify-link acted on that answer. It passes on the commit before the change.
func TestPH07LookupsThatPickOneSilentlyPostgres(t *testing.T) {
	l := newPH07Links(t)
	ctx := context.Background()
	id, err := l.players.FindByDisplayName(ctx, l.rowA, l.dupeName)
	if err != nil || id != l.dupeNew {
		t.Fatalf("FindByDisplayName = %d, %v; it returns the most recently seen of the two (%d)", id, err, l.dupeNew)
	}
	repo := repository.NewLinkRepository(l.pool)
	member, player, ok, err := repo.GetPendingLinkByPlayerName(ctx, l.rowA, l.dupeName)
	if err != nil || !ok || (player != l.dupeOld && player != l.dupeNew) {
		t.Fatalf("GetPendingLinkByPlayerName = %q, %d, %v, %v; it returns one of the two requests", member, player, ok, err)
	}
	t.Logf("of two players named the same, the name lookup returned player %d and the pending-link lookup the request of %s, both without a hint of the other", id, member)
}
