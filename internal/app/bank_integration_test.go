//go:build integration

package app

import (
	"bytes"
	"context"
	"fmt"
	"image/png"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/channelmodules"
	"github.com/yourname/dayz-killfeed/internal/economy"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// open opens a member's private bank from the public terminal.
func (w *moduleWorld) open(f installationFixture, user string) moduleReply {
	w.t.Helper()
	return w.press(f, user, w.panel(f, channelmodules.Bank).button(w.t, "Open my bank"), nil)
}

// go_ presses a button of a reply by its label.
func (w *moduleWorld) tap(f installationFixture, user string, r moduleReply, label string) moduleReply {
	w.t.Helper()
	return w.press(f, user, r.button(w.t, label), nil)
}

// fill submits the form a button opened.
func (w *moduleWorld) fill(f installationFixture, user string, form moduleReply, field, value string) moduleReply {
	w.t.Helper()
	if form.kind != replyModal {
		w.t.Fatalf("no form: %s", form.text())
	}
	return w.send(f, user, discordgo.InteractionModalSubmit, discordgo.ModalSubmitInteractionData{CustomID: form.data.CustomID, Components: []discordgo.MessageComponent{
		&discordgo.ActionsRow{Components: []discordgo.MessageComponent{&discordgo.TextInput{CustomID: field, Value: value}}}}}, nil)
}

func (w *moduleWorld) pockets(f installationFixture, player int64) (wallet, bank int64) {
	w.t.Helper()
	acc, err := w.a.EconomyChannels.BankAccount(context.Background(), w.guildOf(f), player)
	if err != nil {
		w.t.Fatal(err)
	}
	return acc.Wallet, acc.Bank
}

func (w *moduleWorld) books(f installationFixture) {
	w.t.Helper()
	w.ledgerIntegrity(f)
	if bad, err := w.a.EconomyChannels.ReconcileBank(context.Background(), w.guildOf(f)); err != nil || len(bad) > 0 {
		w.t.Fatalf("the bank doesn't add up for %v (%v)", bad, err)
	}
}

func disabled(r moduleReply, label string) bool {
	for _, row := range r.data.Components {
		for _, c := range row.(discordgo.ActionsRow).Components {
			if b, ok := c.(discordgo.Button); ok && strings.HasPrefix(b.Label, label) {
				return b.Disabled
			}
		}
	}
	return false
}

func TestBankTerminalHomeAndPrivacyPostgres(t *testing.T) {
	// The first picture of a process can take longer than an answer waits; what happens then has its own
	// test (TestBankSlowCardAndTerminalUpgradePostgres). Here the card itself is looked at.
	wait := bankCardWait
	bankCardWait = 30 * time.Second
	defer func() { bankCardWait = wait }()
	w := newModuleWorld(t)
	f, a, b := w.a1, w.players[0], w.players[1]
	w.setup(f)
	terminal := w.says(w.panel(f, channelmodules.Bank), "Champions Bank")
	for _, label := range []string{"Open my bank", "Banking guide", "Link account"} {
		terminal.button(t, label)
	}
	w.says(w.tap(f, a, terminal, "Banking guide"), "Fees: none")
	w.says(w.open(f, a), "Link your gamertag")
	pa, pb := w.linkPlayer(f, a, "Alpha_One"), w.linkPlayer(f, b, "Bravo_Two")
	w.fund(f, pa, 12345)
	w.fund(f, pb, 77)
	home := w.says(w.says(w.open(f, a), "Alpha\\_One"), "Wallet: **12,345 pts**")
	w.says(w.says(home, "Bank: **0 pts**"), "Net worth: **12,345 pts**")
	w.says(w.says(home, "Number 1"), "Not offered here")
	if home.kind != replyPrivate || home.data.Embeds[0].Timestamp == "" {
		t.Fatal("the bank isn't private, or doesn't say when it was read")
	}
	// The card is there and is a real picture.
	if len(home.data.Files) != 1 || home.data.Embeds[0].Image == nil || home.data.Embeds[0].Image.URL != "attachment://"+home.data.Files[0].Name {
		t.Fatalf("no card: %+v", home.data.Files)
	}
	raw, _ := io.ReadAll(home.data.Files[0].Reader)
	if _, err := png.Decode(bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	// Whoever presses a button gets their own account, also with somebody else's button.
	stolen := w.tap(f, b, home, "Refresh")
	w.says(stolen, "Wallet: **77 pts**")
	if strings.Contains(stolen.text(), "Alpha") || stolen.kind != replyUpdate {
		t.Fatal("a button gave somebody else's account")
	}
	// The terminal never shows anyone's figures.
	if text := w.panel(f, channelmodules.Bank).text(); strings.Contains(text, "12,345") || strings.Contains(text, "Alpha") {
		t.Fatal("the terminal shows a balance")
	}
	// Another Discord server knows nothing of this money.
	w.setup(w.b1)
	pf := w.linkPlayer(w.b1, a, "Alpha_One")
	w.says(w.open(w.b1, a), "Wallet: **0 pts**")
	w.says(w.press(w.b1, a, w.id(f, "bk"), nil), "isn't open")
	if x, y := w.pockets(w.b1, pf); x != 0 || y != 0 {
		t.Fatal("balances crossed over")
	}
	// Every screen leads back, and leaving a screen with a picture takes the picture away.
	help := w.tap(f, a, home, "Help")
	if help.data.Attachments == nil || len(*help.data.Attachments) != 0 {
		t.Fatal("the card stays on the next screen")
	}
	w.says(w.tap(f, a, help, "Open my bank"), "12,345")
}

func TestBankDepositAndWithdrawPostgres(t *testing.T) {
	w := newModuleWorld(t)
	f, a := w.a1, w.players[0]
	w.setup(f)
	pa := w.linkPlayer(f, a, "Alpha_One")
	w.says(w.tap(f, a, w.open(f, a), "Deposit"), "Your wallet is empty")
	w.fund(f, pa, 7500)
	how := w.says(w.tap(f, a, w.open(f, a), "Deposit"), "How much")
	if disabled(how, "1,000") || disabled(how, "5,000") || !disabled(how, "10,000") || disabled(how, "Max • 7,500") {
		t.Fatal("the quick amounts don't fit the balance")
	}
	check := w.says(w.tap(f, a, how, "5,000"), "7,500 pts → **2,500 pts**")
	w.says(w.says(check, "0 pts → **5,000 pts**"), "Fee: None")
	if x, y := w.pockets(f, pa); x != 7500 || y != 0 {
		t.Fatal("the summary already moved points")
	}
	confirm := check.button(t, "Confirm deposit")
	var wg sync.WaitGroup
	for n := 0; n < 12; n++ {
		wg.Add(1)
		go func() { defer wg.Done(); w.press(f, a, confirm, nil) }()
	}
	wg.Wait()
	done := w.says(w.says(w.press(f, a, confirm, nil), "Nothing was moved twice"), "Reference: #")
	w.says(w.says(done, "Wallet: **2,500 pts**"), "Bank: **5,000 pts**")
	if len(done.data.Files) != 1 {
		t.Fatal("no new card on the receipt")
	}
	if n := w.count(`SELECT COUNT(*) FROM bank_movements WHERE guild_id=$1`, w.guildOf(f)); n != 1 {
		t.Fatalf("%d deposits", n)
	}
	w.books(f)
	// Typed amounts, right and wrong.
	how = w.tap(f, a, w.tap(f, a, done, "Home"), "Withdraw")
	form := w.tap(f, a, how, "Other amount")
	for _, bad := range []string{"-5", "0", "10.5", "abc", "1e3", "99999999999999999999"} {
		w.says(w.fill(f, a, form, "amount", bad), "whole number")
	}
	short := w.says(w.fill(f, a, form, "amount", "5,001"), "You have 5,000 available, but you're attempting to withdraw 5,001. Enter a smaller amount.")
	short.button(t, "Change amount")
	short.button(t, "Home")
	receipt := w.tap(f, a, w.fill(f, a, form, "amount", "1 000"), "Confirm withdrawal")
	w.says(w.says(receipt, "Wallet: **3,500 pts**"), "Bank: **4,000 pts**")
	// "Max" takes everything there is.
	w.says(w.tap(f, a, w.tap(f, a, w.tap(f, a, receipt, "Another withdrawal"), "Max"), "Confirm withdrawal"), "Bank: **0 pts**")
	// The balance changed between the summary and the confirmation.
	late := w.tap(f, a, w.tap(f, a, w.tap(f, a, w.open(f, a), "Deposit"), "Max"), "Confirm deposit")
	w.says(late, "Bank: **7,500 pts**")
	stale := w.tap(f, a, w.tap(f, a, w.tap(f, a, late, "Home"), "Withdraw"), "5,000").button(t, "Confirm")
	w.tap(f, a, w.tap(f, a, w.tap(f, a, w.open(f, a), "Withdraw"), "Max"), "Confirm")
	w.says(w.press(f, a, stale, nil), "You have 0 available")
	// Old and made-up confirmations.
	w.says(w.press(f, a, w.id(f, "bkok", "d", 0, 100, interactionID(time.Now().Add(-time.Hour))), nil), "expired")
	for _, id := range []string{w.id(f, "bkok", "d", 0, -100, interactionID(time.Now())), w.id(f, "bkok", "x", 0, 100, interactionID(time.Now())), w.id(f, "bkok", "d", pa, 100, interactionID(time.Now())), w.id(f, "bkok", "d", 0, 100, "now"), w.id(f, "bkok"), w.id(f, "bkrev", "d", 0, -3)} {
		w.says(w.press(f, a, id, nil), "out of date")
	}
	if x, y := w.pockets(f, pa); x != 7500 || y != 0 {
		t.Fatalf("%d and %d", x, y)
	}
	// Limits and paused deposits. Taking points out always works.
	w.tap(f, a, w.tap(f, a, w.tap(f, a, w.open(f, a), "Deposit"), "5,000"), "Confirm")
	w.expect(w.do("PUT", w.url(f, "/settings"), f.OwnerDiscordID, map[string]any{"economy": map[string]any{"bankMoveMax": 2000, "bankShortcuts": []int64{500, 1500}, "bankName": "Vault 7"}}), 200, "limit")
	how = w.says(w.tap(f, a, w.says(w.open(f, a), "Vault 7"), "Withdraw"), "1 to 2,000 pts")
	how.button(t, "Max • 2,000")
	how.button(t, "1,500")
	w.says(w.fill(f, a, w.tap(f, a, how, "Other amount"), "amount", "2001"), "Outside the limits")
	w.says(w.press(f, a, w.id(f, "bkok", "w", 0, 2001, interactionID(time.Now())), nil), "over the limit")
	w.expect(w.do("PUT", w.url(f, "/settings"), f.OwnerDiscordID, map[string]any{"economy": map[string]any{"bankDeposits": false}}), 200, "pause deposits")
	home := w.says(w.open(f, a), "Vault 7") // the other settings stayed
	w.says(w.press(f, a, w.id(f, "bkok", "d", 0, 10, interactionID(time.Now())), nil), "doesn't take deposits")
	w.says(w.press(f, a, w.id(f, "bkamt", "d"), nil), "doesn't take deposits")
	w.says(w.tap(f, a, w.tap(f, a, w.tap(f, a, home, "Withdraw"), "Max"), "Confirm"), "Bank: **3,000 pts**")
	for _, r := range home.data.Components {
		for _, c := range r.(discordgo.ActionsRow).Components {
			if c.(discordgo.Button).Label == "Deposit" {
				t.Fatal("a deposit button while deposits are paused")
			}
		}
	}
	w.books(f)
}

func TestBankTransferPostgres(t *testing.T) {
	w := newModuleWorld(t)
	f, a, b := w.a1, w.players[0], w.players[1]
	w.setup(f)
	pa := w.linkPlayer(f, a, "Alpha_One")
	w.fund(f, pa, 2500)
	who := w.says(w.tap(f, a, w.open(f, a), "Transfer"), "Who gets the points")
	menu := who.button(t, "Pick a member")
	w.says(w.press(f, a, menu, []string{b}), "hasn't linked a gamertag")
	pb := w.linkPlayer(f, b, "Bravo_Two")
	w.says(w.press(f, a, menu, []string{b}), "Bravo\\_Two")
	w.says(w.press(f, a, menu, []string{a}), "yourself")
	form := w.tap(f, a, who, "Type a gamertag")
	w.says(w.fill(f, a, form, "name", "Zulu%"), "Player not found")
	near := w.says(w.fill(f, a, form, "name", "brav"), "come close")
	w.says(w.press(f, a, near.button(t, "Pick the player"), []string{fmt.Sprint(pb)}), "How much")
	how := w.fill(f, a, form, "name", "@bravo_two")
	short := w.fill(f, a, w.tap(f, a, how, "Other amount"), "amount", "5000")
	w.says(short, "You have 2,500 available in your wallet, but you're attempting to transfer 5,000. Enter a smaller amount.")
	check := w.fill(f, a, w.tap(f, a, w.tap(f, a, short, "Change amount"), "Other amount"), "amount", "600")
	for _, want := range []string{"Recipient: Bravo\\_Two", "They get: 600 pts", "You pay: 600 pts", "Fee: None", "2,500 pts → **1,900 pts**", "can't be taken back"} {
		w.says(check, want)
	}
	confirm := check.button(t, "Confirm transfer")
	var wg sync.WaitGroup
	for n := 0; n < 10; n++ {
		wg.Add(1)
		go func() { defer wg.Done(); w.press(f, a, confirm, nil) }()
	}
	wg.Wait()
	done := w.says(w.press(f, a, confirm, nil), "Nothing was moved twice")
	if w.balance(f, pa) != 1900 || w.balance(f, pb) != 600 {
		t.Fatalf("%d and %d", w.balance(f, pa), w.balance(f, pb))
	}
	// The receipt's reference is the one both the history and staff see.
	list := w.tap(f, a, done, "Transactions")
	w.says(w.says(list, "Sent to Bravo"), "🔴 −600 pts • Points sent")
	ref := done.data.Embeds[0].Fields[slices.IndexFunc(done.data.Embeds[0].Fields, func(x *discordgo.MessageEmbedField) bool { return x.Name == "Reference" })].Value
	w.says(list, ref)
	w.says(w.tap(f, b, w.open(f, b), "Transactions"), "🟢 +600 pts • Points received")
	// The same press looked up: still the one transfer. One that never happened: says so.
	status := strings.Replace(confirm, ":bkok:", ":bkst:", 1)
	w.says(w.press(f, a, status, nil), "Transfer complete")
	w.says(w.press(f, a, w.id(f, "bkst", "t", pb, 5, interactionID(time.Now())), nil), "didn't go through")
	// Points in the bank are pointed out when the wallet is short.
	w.tap(f, a, w.tap(f, a, w.tap(f, a, w.open(f, a), "Deposit"), "1,000"), "Confirm")
	w.says(w.fill(f, a, w.tap(f, a, w.press(f, a, menu, []string{b}), "Other amount"), "amount", "1500"), "withdraw some of the 1,000 in your bank").button(t, "Withdraw")
	// Nobody outside this Discord server can be paid.
	foreign := w.linkPlayer(w.b1, w.players[2], "Foreign")
	for _, action := range []string{"bkamt", "bkrev", "bkok"} {
		args := map[string][]any{"bkamt": {"t", foreign}, "bkrev": {"t", foreign, 5}, "bkok": {"t", foreign, 5, interactionID(time.Now())}}[action]
		r := w.press(f, a, w.id(f, action, args...), nil)
		if text := r.text(); !strings.Contains(text, "isn't on this Discord server") || strings.Contains(text, "Foreign") {
			t.Fatalf("%s: %s", action, text)
		}
	}
	if w.balance(w.b1, foreign) != 0 {
		t.Fatal("points left the Discord server")
	}
	w.expect(w.do("PUT", w.url(f, "/settings"), f.OwnerDiscordID, map[string]any{"economy": map[string]any{"playerTransfers": false}}), 200, "transfers off")
	w.says(w.press(f, a, w.id(f, "bkto", "t"), nil), "can't send each other points")
	w.says(w.press(f, a, w.id(f, "bkok", "t", pb, 5, interactionID(time.Now())), nil), "can't send each other points")
	w.says(w.panel(f, channelmodules.MoneyTransfers), "can't send each other points")
	w.books(f)
}

func TestBankInterruptionsPostgres(t *testing.T) {
	w := newModuleWorld(t)
	ctx := context.Background()
	f, a := w.a1, w.players[0]
	w.setup(f)
	pa := w.linkPlayer(f, a, "Alpha_One")
	w.fund(f, pa, 1000)
	exec := func(sql string) {
		t.Helper()
		if _, err := w.a.DB.Pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { // whatever happens below, the next test finds the tables where they belong
		_, _ = w.a.DB.Pool.Exec(ctx, `DROP TRIGGER IF EXISTS bank_test_fail ON bank_movements; DROP FUNCTION IF EXISTS bank_test_fail; ALTER TABLE IF EXISTS bank_movements_away RENAME TO bank_movements; ALTER TABLE IF EXISTS ges_away RENAME TO guild_economy_settings`)
	})
	confirm := w.tap(f, a, w.tap(f, a, w.open(f, a), "Deposit"), "1,000").button(t, "Confirm")
	// The database fails in the middle of the move: everything is undone, and that is what the
	// player reads, with a retry that is the same request.
	exec(`CREATE FUNCTION bank_test_fail() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'broken'; END $$ LANGUAGE plpgsql; CREATE TRIGGER bank_test_fail BEFORE INSERT ON bank_movements FOR EACH ROW EXECUTE FUNCTION bank_test_fail()`)
	broken := w.says(w.press(f, a, confirm, nil), "did not go through, and nothing was moved")
	if strings.Contains(broken.text(), "broken") {
		t.Fatal("a raw error reached the player")
	}
	if x, y := w.pockets(f, pa); x != 1000 || y != 0 {
		t.Fatalf("half a move was kept: %d and %d", x, y)
	}
	exec(`DROP TRIGGER bank_test_fail ON bank_movements; DROP FUNCTION bank_test_fail`)
	if again := broken.button(t, "Try again"); again != confirm {
		t.Fatal("the retry is a different request")
	}
	// Not even the look-up works: the player is told to check first, not to do it again.
	exec(`ALTER TABLE bank_movements RENAME TO bank_movements_away`)
	waiting := w.says(w.press(f, a, confirm, nil), "can't say yet")
	w.says(w.tap(f, a, waiting, "View transaction status"), "can't say yet")
	exec(`ALTER TABLE bank_movements_away RENAME TO bank_movements`)
	w.says(w.tap(f, a, waiting, "View transaction status"), "didn't go through")
	w.says(w.press(f, a, confirm, nil), "Deposit complete")
	w.says(w.tap(f, a, waiting, "View transaction status"), "Deposit complete")
	// A screen that can't be read says so and changes nothing.
	open := w.panel(f, channelmodules.Bank).button(t, "Open my bank")
	exec(`ALTER TABLE guild_economy_settings RENAME TO ges_away`)
	busy := w.press(f, a, open, nil)
	exec(`ALTER TABLE ges_away RENAME TO guild_economy_settings`)
	w.says(w.tap(f, a, w.says(busy, "The bank is busy"), "Try again"), "Bank: **1,000 pts**")
	w.books(f)
}

func TestBankPagesPostgres(t *testing.T) {
	w := newModuleWorld(t)
	ctx := context.Background()
	f, a, b := w.a1, w.players[0], w.players[1]
	w.setup(f)
	guild, server := w.gameContext(f)
	pa, pb := w.linkPlayer(f, a, "Alpha_One"), w.linkPlayer(f, b, "Bravo_Two")
	w.says(w.tap(f, a, w.open(f, a), "Daily reward"), "no daily reward")
	set, err := w.a.Upgrades.Settings(ctx, server)
	if err != nil {
		t.Fatal(err)
	}
	set.DailyLoginCredits, set.DailyLoginStreakBonus = 100, 10
	if _, err := w.a.Upgrades.SaveSettings(ctx, server, set, "test", time.Now()); err != nil {
		t.Fatal(err)
	}
	day := w.says(w.tap(f, a, w.says(w.open(f, a), "Play today for 100 pts"), "Daily reward"), "to unlock **100 pts**")
	if !disabled(day, "Not unlocked yet") {
		t.Fatal("a reward that isn't there can be claimed")
	}
	w.says(w.press(f, a, w.id(f, "bkclaim", server), nil), "to unlock")
	for n := 0; n < 2; n++ {
		if _, err := w.a.DB.Pool.Exec(ctx, `INSERT INTO player_daily_activity(guild_id,server_id,player_id,day,observed_seconds,sessions,first_seen_at,last_seen_at) VALUES($1,$2,$3,(NOW() AT TIME ZONE 'UTC')::date-$4::int,600,1,NOW(),NOW())`, guild, server, pa, n); err != nil {
			t.Fatal(err)
		}
	}
	day = w.says(w.tap(f, a, w.says(w.open(f, a), "**110 pts** ready to claim"), "Daily reward"), "2 days in a row")
	claim := day.button(t, "Claim 110 pts")
	var wg sync.WaitGroup
	for n := 0; n < 10; n++ {
		wg.Add(1)
		go func() { defer wg.Done(); w.press(f, a, claim, nil) }()
	}
	wg.Wait()
	w.a.runDailyPlayReward(ctx, guild, repository.UpgradeServer{ServerID: server, Settings: set}, time.Now().UTC())
	w.press(f, a, w.id(f, "daily"), nil) // the daily rewards channel
	if got := w.balance(f, pa); got != 110 {
		t.Fatalf("balance %d, want one reward of 110", got)
	}
	if !disabled(w.says(w.press(f, a, claim, nil), "Received"), "Already received") {
		t.Fatal("the claim button is still on")
	}
	w.says(w.press(f, a, w.id(f, "bkclaim", w.server(w.b1)), nil), "isn't part of this bank")

	// A payment that breaks half-way: the player is told to look again, and gets it once.
	if _, err := w.a.DB.Pool.Exec(ctx, `INSERT INTO player_daily_activity(guild_id,server_id,player_id,day,observed_seconds,sessions,first_seen_at,last_seen_at) VALUES($1,$2,$3,(NOW() AT TIME ZONE 'UTC')::date,600,1,NOW(),NOW())`, guild, server, pb); err != nil {
		t.Fatal(err)
	}
	service := w.a.EconomyService
	w.a.EconomyService = economy.NewService(failingLedger{w.a.Economy}, nil)
	unsure := w.says(w.press(f, b, claim, nil), "only ever paid once")
	w.a.EconomyService = service
	w.says(w.tap(f, b, unsure, "Check again"), "ready to claim")
	w.says(w.press(f, b, claim, nil), "added to your wallet")

	// Transactions, page by page and by kind.
	for n := 0; n < 6; n++ {
		w.fund(f, pa, int64(1000+n))
	}
	list := w.tap(f, a, w.open(f, a), "Transactions")
	if !disabled(list, "Newer") || disabled(list, "Older") {
		t.Fatal("wrong page buttons")
	}
	last := w.says(w.tap(f, a, list, "Older"), "Daily play reward")
	if disabled(last, "Newer") || !disabled(last, "Older") {
		t.Fatal("wrong page buttons on the last page")
	}
	if back := w.tap(f, a, last, "Newer"); back.text() != list.text() {
		t.Fatal("going back shows something else")
	}
	kinds := list.button(t, "Show")
	only := w.says(w.press(f, a, kinds, []string{"rewards"}), "Daily play reward")
	if strings.Contains(only.text(), "Admin") {
		t.Fatal("the filter lets others through")
	}
	w.says(w.press(f, a, kinds, []string{"shop"}), "No transactions of this kind")

	// The rich list counts both pockets, here and in its own channel.
	w.fund(f, pb, 6900)
	w.tap(f, a, w.tap(f, a, w.tap(f, a, w.open(f, a), "Deposit"), "Max"), "Confirm")
	w.fund(f, pa, 5000)
	rich := w.says(w.says(w.tap(f, a, w.open(f, a), "Rich list"), "🥇 **Alpha\\_One** • 11,125"), "Number **1**")
	w.says(w.panel(f, channelmodules.RichList), "🥇 **Alpha\\_One** • 11,125")
	hidden := w.says(w.tap(f, a, rich, "Hide me"), "You're hidden")
	w.says(w.open(f, a), "Rich list: Hidden")
	w.says(w.tap(f, a, hidden, "Show me"), "Number **1**")

	// Bounties inside the bank are the same bounties.
	page := w.says(w.tap(f, a, w.open(f, a), "Bounties"), "Nobody is wanted")
	who := w.says(w.tap(f, a, page, "Place a bounty"), "Who is wanted")
	how := w.press(f, a, who.button(t, "Pick a member"), []string{b})
	w.says(w.fill(f, a, w.tap(f, a, how, "Other amount"), "amount", "99"), "Outside the limits")
	placed := w.says(w.tap(f, a, w.tap(f, a, how, "1,000"), "Place the bounty"), "Bounty placed")
	w.says(placed, "Wallet: **4,000 pts**")
	w.says(w.press(f, a, w.id(f, "bkbty"), nil), "Bravo\\_Two")
	w.says(w.panel(f, channelmodules.Bounties), "Bravo\\_Two")
	w.says(w.press(f, a, w.id(f, "bkmine"), nil), "active")
	if len(w.bot.events) != 1 {
		t.Fatalf("%d announcements", len(w.bot.events))
	}
	w.books(f)

	// Staff see and reach both pockets.
	bank, err := w.a.EconomyService.Bank(ctx, guild, pa)
	if err != nil || bank != 6125 {
		t.Fatalf("bank %d %v", bank, err)
	}
	if _, err := w.a.EconomyService.AdminDebit(ctx, economy.Request{GuildID: guild, PlayerID: pa, Amount: 10000, ReferenceID: "fine", Actor: "staff"}); err != nil {
		t.Fatal(err)
	}
	if x, y := w.pockets(f, pa); x != 0 || y != 125 {
		t.Fatalf("%d and %d after the debit", x, y)
	}
	w.books(f)
}

func TestBankSlowCardAndTerminalUpgradePostgres(t *testing.T) {
	w := newModuleWorld(t)
	f, a := w.a1, w.players[0]
	w.setup(f)
	w.fund(f, w.linkPlayer(f, a, "Alpha_One"), 100)
	open := w.panel(f, channelmodules.Bank).button(t, "Open my bank")
	wait := bankCardWait
	bankCardWait = 0
	defer func() { bankCardWait = wait }()
	var pictures []*discordgo.MessageEmbed
	w.later = func(e []*discordgo.MessageEmbed, file *discordgo.File) { pictures = append(pictures, e...) }
	first := w.says(w.press(f, a, open, nil), "100 pts")
	if len(first.data.Files) == 0 && len(pictures) != 1 { // a ready card may still win the race
		t.Fatal("the late card never came")
	}
	// The member has gone on: the late card must not bring the old screen back.
	m := &modulePress{a: w.a, i: &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{ID: "1"}}, user: &repository.AppUser{DiscordUserID: "5"}, later: w.later,
		reply: func(string, *discordgo.InteractionResponseData) { w.a.bank.opened("5", "2") }}
	pictures = nil
	m.showCard(context.Background(), &discordgo.MessageEmbed{Title: "Old"}, nil, "Champions Bank", repository.BankAccount{PlayerID: 9, Name: "Someone", Bank: 1})
	if len(pictures) != 0 {
		t.Fatal("an old screen was drawn over the new one")
	}

	// A terminal of the first version is reported as old and turned into the new one in place.
	ch, _ := w.state(f, channelmodules.Bank)["channelId"].(string)
	id := w.msgs.in(ch)[0].ID
	w.msgs.mu.Lock()
	for _, x := range w.msgs.msgs {
		if x.ID == id {
			x.Embeds, x.Components = []*discordgo.MessageEmbed{{Title: "🏦 Bank", Description: "old"}}, nil
		}
	}
	w.msgs.mu.Unlock()
	if _, err := w.a.DB.Pool.Exec(context.Background(), `UPDATE installation_channel_modules SET panel_version=1 WHERE installation_id=$1 AND channel_type='bank'`, f.InstallationID); err != nil {
		t.Fatal(err)
	}
	w.expect(w.do("POST", w.url(f, "/repair"), f.OwnerDiscordID, map[string]any{"types": []string{"bank"}}), 200, "repair")
	now := w.says(w.panel(f, channelmodules.Bank), "Open my bank")
	if got := w.msgs.in(ch); len(got) != 1 || got[0].ID != id {
		t.Fatalf("%d terminals after the repair", len(got))
	}
	now.button(t, "Banking guide")

	// Settings that make no sense are refused, and the page's preview has no broken picture.
	for _, bad := range []map[string]any{{"bankShortcuts": []int64{5, 5}}, {"bankShortcuts": []int64{0}}, {"bankShortcuts": []int64{1, 2, 3, 4, 5}}, {"bankMoveMax": -1}, {"bankName": strings.Repeat("x", 41)}, {"bankName": "a\nb"}, {"bankDeposits": "yes"}} {
		w.expect(w.do("PUT", w.url(f, "/settings"), f.OwnerDiscordID, map[string]any{"economy": bad}), 400, fmt.Sprint(bad))
	}
	if body := string(w.expect(w.do("GET", w.url(f, "/bank/preview"), f.OwnerDiscordID, nil), 200, "preview").Body); strings.Contains(body, "attachment://") {
		t.Fatal("the preview refers to a file it doesn't have")
	}
}

// TestBankTimingsPostgres measures the bank with a full server's data: BANK_TIMINGS=1.
func TestBankTimingsPostgres(t *testing.T) {
	if os.Getenv("BANK_TIMINGS") == "" {
		t.Skip("BANK_TIMINGS is not set")
	}
	w := newModuleWorld(t)
	ctx := context.Background()
	f, a, b := w.a1, w.players[0], w.players[1]
	w.setup(f)
	guild, server := w.gameContext(f)
	pa := w.linkPlayer(f, a, "Alpha_One")
	w.linkPlayer(f, b, "Bravo_Two")
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := w.a.DB.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO players(guild_id,dayz_player_id,display_name) SELECT $1,'timing-'||n,'Timing_'||n FROM generate_series(1,5000) n`, guild)
	exec(`INSERT INTO player_points(guild_id,player_id,balance) SELECT guild_id,id,id%9000 FROM players WHERE guild_id=$1 AND dayz_player_id LIKE 'timing-%'`, guild)
	exec(`INSERT INTO point_transactions(guild_id,player_id,amount,balance_after,reason_type,source_key,created_at) SELECT guild_id,id,1,1,'SYSTEM_REWARD','t'||n,NOW()-n*interval '1 hour' FROM players,generate_series(1,40) n WHERE guild_id=$1 AND dayz_player_id LIKE 'timing-%'`, guild)
	exec(`INSERT INTO player_daily_activity(guild_id,server_id,player_id,day,observed_seconds,sessions,first_seen_at,last_seen_at) SELECT $1,$2,id,(NOW() AT TIME ZONE 'UTC')::date-n,600,1,NOW(),NOW() FROM players,generate_series(0,6) n WHERE guild_id=$1 AND dayz_player_id LIKE 'timing-%'`, guild, server)
	exec(`ANALYZE players; ANALYZE player_points; ANALYZE point_transactions; ANALYZE player_daily_activity`)
	set, _ := w.a.Upgrades.Settings(ctx, server)
	set.DailyLoginCredits = 100
	if _, err := w.a.Upgrades.SaveSettings(ctx, server, set, "test", time.Now()); err != nil {
		t.Fatal(err)
	}
	w.fund(f, pa, 10_000_000)
	const rounds = 100
	measure := func(name string, run func(n int)) {
		took := make([]time.Duration, rounds)
		for n := range took {
			start := time.Now()
			run(n)
			took[n] = time.Since(start)
		}
		slices.Sort(took)
		t.Logf("%-34s p50 %7.1f ms   p95 %7.1f ms   max %7.1f ms", name, ms(took[rounds/2]), ms(took[rounds*95/100]), ms(took[rounds-1]))
	}
	to := w.press(f, a, w.id(f, "bkto", "t"), nil).button(t, "Pick a member")
	measure("Balance alone (database)", func(int) { w.pockets(f, pa) })
	measure("Open my bank, new card each time", func(n int) {
		exec(`UPDATE player_points SET balance=balance+1 WHERE guild_id=$1 AND player_id=$2`, guild, pa)
		w.press(f, a, w.id(f, "bk"), nil)
	})
	measure("Home again, same card", func(int) { w.press(f, a, w.id(f, "bk"), nil) })
	measure("Deposit screen", func(int) { w.press(f, a, w.id(f, "bkamt", "d"), nil) })
	measure("Deposit summary", func(int) { w.press(f, a, w.id(f, "bkrev", "d", 0, 1000), nil) })
	measure("Choose a recipient", func(int) { w.press(f, a, to, []string{b}) })
	measure("Transactions page", func(int) { w.press(f, a, w.id(f, "bkhist"), nil) })
	measure("Daily reward screen", func(int) { w.press(f, a, w.id(f, "bkday"), nil) })
	measure("Rich list", func(int) { w.press(f, a, w.id(f, "bkrich"), nil) })
	measure("Bounties", func(int) { w.press(f, a, w.id(f, "bkbty"), nil) })
	key := func(kind string, n int) string { return fmt.Sprintf("%s%04d", interactionID(time.Now())[:15], n) }
	measure("Confirm deposit, with receipt", func(n int) {
		w.says(w.press(f, a, w.id(f, "bkok", "d", 0, 1000, key("d", n)), nil), "Deposit complete")
	})
	measure("Confirm withdrawal, with receipt", func(n int) {
		w.says(w.press(f, a, w.id(f, "bkok", "w", 0, 500, key("w", 1000+n)), nil), "Withdrawal complete")
	})
	pb, _ := w.a.Links.GetVerifiedPlayerByDiscord(ctx, guild, b)
	measure("Confirm transfer, with receipt", func(n int) {
		w.says(w.press(f, a, w.id(f, "bkok", "t", pb, 100, key("t", 2000+n)), nil), "Transfer complete")
	})
}

type failingLedger struct{ *repository.EconomyRepository }

func (failingLedger) Credit(context.Context, repository.LedgerParams) (repository.LedgerEntry, error) {
	return repository.LedgerEntry{}, fmt.Errorf("connection reset")
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
