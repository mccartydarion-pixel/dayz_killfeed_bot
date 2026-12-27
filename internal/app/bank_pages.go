package app

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/channelmodules"
	"github.com/yourname/dayz-killfeed/internal/economy"
	"github.com/yourname/dayz-killfeed/internal/presentation"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The bank's other screens: daily rewards, transactions, the rich list and bounties. They show the
// same data, and use the same rules and payments, as the channels of those names.

// --- daily rewards -----------------------------------------------------------------------------------

// dailyOffer is today's reward on one DayZ server, for one player.
type dailyOffer struct {
	serverID int64
	set      repository.UpgradeSettings
	day      time.Time
	streak   int // 0 = not seen on the server today
	paid     bool
}

func (d dailyOffer) amount() int64 {
	return dailyReward(d.set.DailyLoginCredits, d.set.DailyLoginStreakBonus, max(d.streak, 1))
}

func (d dailyOffer) ready() bool { return d.streak > 0 && !d.paid }

// dailyOffer reads one server's offer; ok is false when the server has no daily reward.
func (a *App) dailyOffer(ctx context.Context, guildID, serverID, player int64) (d dailyOffer, ok bool, err error) {
	d = dailyOffer{serverID: serverID, day: time.Now().UTC().Truncate(24 * time.Hour)}
	if d.set, err = a.Upgrades.Settings(ctx, serverID); err != nil || d.set.DailyLoginCredits <= 0 {
		return d, false, err
	}
	days, err := a.Upgrades.PlayerPlayDays(ctx, serverID, player, d.day)
	if err != nil {
		return d, false, err
	}
	d.streak = playStreak(days)
	d.paid, err = a.EconomyChannels.HasReward(ctx, guildID, player, dailyReference(serverID, d.day))
	return d, err == nil, err
}

// dailyOffers are today's rewards on every server of this bank that has one.
func (m *modulePress) dailyOffers(ctx context.Context, player int64) ([]dailyOffer, error) {
	var out []dailyOffer
	for _, t := range m.bankServers() {
		d, ok, err := m.a.dailyOffer(ctx, m.scope.GuildRowID, t.ServerID, player)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, d)
		}
	}
	return out, nil
}

// dailySummary is the home screen's one line about them.
func dailySummary(days []dailyOffer, err error) string {
	if err != nil {
		return "Couldn't be loaded"
	}
	var ready int64
	best, paid := int64(0), false
	for _, d := range days {
		if d.ready() {
			ready += d.amount()
		}
		best, paid = max(best, d.amount()), paid || d.paid
	}
	switch {
	case len(days) == 0:
		return "Not offered here"
	case ready > 0:
		return "**" + pts(ready) + "** ready to claim"
	case paid:
		return "Received • next " + nextDay(days[0].day)
	}
	return "Play today for " + pts(best)
}

func bankDaily(ctx context.Context, m *modulePress) {
	if player := m.bankPlayer(ctx); player != 0 {
		m.dailyScreen(ctx, player, "", presentation.Gold)
	}
}

func (m *modulePress) dailyScreen(ctx context.Context, player int64, news string, color int) {
	days, err := m.dailyOffers(ctx, player)
	if err != nil {
		m.bankFailed("load the daily reward", err)
		return
	}
	e := m.bankEmbed("🎁 Daily reward", color)
	if len(days) == 0 {
		e.Description = "This server has no daily reward right now."
		m.show("", e, buttonRow(m.homeButton()))
		return
	}
	e.Description = "Play each day to earn points. The reward also arrives by itself soon after Champion sees you on the server; claiming gets it at once."
	if news != "" {
		e.Description = news
	}
	var claims []discordgo.MessageComponent
	for _, d := range days {
		title := "Today"
		label := "Claim " + pts(d.amount())
		if len(days) > 1 {
			title = m.serverName(d.serverID)
			label = presentation.Truncate("Claim • "+presentation.CleanName(title, 40), 70)
		}
		var lines []string
		switch {
		case d.paid:
			lines = append(lines, "✅ Received. The next one opens "+nextDay(d.day)+", once you've played.")
		case d.streak > 0:
			lines = append(lines, "🟢 **"+pts(d.amount())+"** ready to claim until "+presentation.Timestamp(d.day.Add(24*time.Hour), 't')+".")
		default:
			lines = append(lines, "⚪ Play on the server today to unlock **"+pts(d.amount())+"**. The day ends "+nextDay(d.day)+".")
		}
		if d.streak > 0 {
			lines = append(lines, "Streak: "+presentation.Plural(int64(d.streak), "day", "days")+" in a row")
		}
		if bonus := d.set.DailyLoginStreakBonus; bonus > 0 {
			lines = append(lines, fmt.Sprintf("Each further day adds %s, up to %s a day", presentation.FormatThousands(bonus), pts(dailyReward(d.set.DailyLoginCredits, bonus, dailyStreakCap))))
		}
		embedField(e, title, strings.Join(lines, "\n"), false)
		b := m.bankButton("🎁", label, discordgo.SuccessButton, "bkclaim", d.serverID)
		if !d.ready() {
			b.Disabled, b.Style = true, discordgo.SecondaryButton
			if len(days) == 1 {
				b.Label = map[bool]string{true: "Already received", false: "Not unlocked yet"}[d.paid]
			}
		}
		if len(claims) < 5 {
			claims = append(claims, b)
		}
	}
	m.show("", e, append(buttonRow(claims...), buttonRow(m.bankButton("🔄", "Check again", discordgo.SecondaryButton, "bkday"),
		m.bankButton("🧾", "My rewards", discordgo.SecondaryButton, "bkhist", "rewards"), m.homeButton())...))
}

func bankClaim(ctx context.Context, m *modulePress) {
	player := m.bankPlayer(ctx)
	if player == 0 {
		return
	}
	serverID, served := m.arg(0), false
	for _, t := range m.bankServers() {
		served = served || t.ServerID == serverID
	}
	if !served {
		m.trouble("🎁 Not available here", "That server isn't part of this bank anymore.")
		return
	}
	d, ok, err := m.a.dailyOffer(ctx, m.scope.GuildRowID, serverID, player)
	if err != nil {
		m.bankFailed("check your reward", err)
		return
	}
	if !ok || !d.ready() { // the screen says which: received, not unlocked, or no reward at all
		m.dailyScreen(ctx, player, "", presentation.Gold)
		return
	}
	res, err := m.a.payDaily(ctx, m.scope.GuildRowID, player, d)
	if err != nil {
		slog.Warn("component=bank", "event", "claim_uncertain", "guild_id", m.scope.GuildRowID, "err", err.Error())
		m.trouble("⏳ Checking your reward", "Champion couldn't confirm the payment just now. Check again in a moment: a day's reward is only ever paid once.", m.bankButton("🔎", "Check again", discordgo.PrimaryButton, "bkday"))
		return
	}
	news := "**" + pts(res.Amount) + "** added to your wallet. You now have **" + pts(res.Balance) + "** there."
	if res.Duplicate {
		news = "You already received today's reward: **" + pts(res.Amount) + "**. Nothing was paid twice."
	} else {
		m.a.modulesChanged(m.scope.InstallationID, channelmodules.RichList)
	}
	m.dailyScreen(ctx, player, news+"\nReference #"+fmt.Sprint(res.TransactionID), presentation.Green)
}

// payDaily pays a day's reward through the ledger. The reference is the day's, shared with the
// automatic payment, so whichever comes first is the only one.
func (a *App) payDaily(ctx context.Context, guildID, player int64, d dailyOffer) (economy.Result, error) {
	return a.EconomyService.Credit(ctx, economy.Request{GuildID: guildID, ServerID: d.serverID, PlayerID: player, Amount: d.amount(), Type: economy.TypeSystemReward,
		ReferenceID: dailyReference(d.serverID, d.day), Description: dailyDescription(d.streak), Actor: "SYSTEM"})
}

// --- transactions ------------------------------------------------------------------------------------

type bankFilter struct {
	key, name string
	repository.TransactionFilter
}

// bankFilters are the kinds of transactions the ledger really has.
var bankFilters = []bankFilter{
	{key: "all", name: "Everything"},
	{"bank", "Deposits and withdrawals", repository.TransactionFilter{Types: []string{economy.TypeBankDeposit, economy.TypeBankWithdrawal}}},
	{"send", "Transfers", repository.TransactionFilter{Types: []string{economy.TypeTransferIn, economy.TypeTransferOut}}},
	{"rewards", "Rewards and prizes", repository.TransactionFilter{Types: []string{economy.TypeSystemReward}, TypePrefix: "EVENT_"}},
	{"bounty", "Bounties", repository.TransactionFilter{Types: []string{economy.TypeBountyClaim, economy.TypeBountyPlaced, economy.TypeBountyRefund}}},
	{"shop", "Shop and services", repository.TransactionFilter{Types: []string{economy.TypeShopPurchase, economy.TypeShopRefund, economy.TypeSecurityPurchase, economy.TypeBaseRent, economy.TypePerkPurchase,
		economy.TypePerkRefund, economy.TypePerkSale, economy.TypePerkSaleRefund, economy.TypePassPurchase, economy.TypePassSale, economy.TypeUAVPurchase, economy.TypeUAVSale}}},
	{"staff", "Staff adjustments", repository.TransactionFilter{Types: []string{economy.TypeAdminCredit, economy.TypeAdminDebit}}},
}

func bankFilterOf(key string) bankFilter {
	for _, f := range bankFilters {
		if f.key == key {
			return f
		}
	}
	return bankFilters[0]
}

// bankLine is a transaction in one line: green for points coming in, red for points going out,
// yellow for a move between the player's own wallet and bank.
func bankLine(t repository.LedgerEntry) string {
	amount := pts(max(t.Amount, -t.Amount))
	switch {
	case t.Type == economy.TypeBankDeposit || t.Type == economy.TypeBankWithdrawal:
		return "🟡 **" + amount + "** • " + economy.TypeLabel(t.Type)
	case t.Amount < 0:
		return "🔴 **−" + amount + "** • " + economy.TypeLabel(t.Type)
	}
	return "🟢 **+" + amount + "** • " + economy.TypeLabel(t.Type)
}

// bankHistory shows a page: "<filter>[:b|a:<id>]" for the page before or after a transaction.
func bankHistory(ctx context.Context, m *modulePress) {
	player := m.bankPlayer(ctx)
	if player == 0 {
		return
	}
	key := m.text(0)
	if v := m.picked(); key == "" && len(v) > 0 {
		key = v[0]
	}
	f := bankFilterOf(key)
	var before, after int64
	switch m.text(1) {
	case "b":
		before = m.arg(2)
	case "a":
		after = m.arg(2)
	}
	page, err := m.a.EconomyChannels.BankHistory(ctx, m.scope.GuildRowID, player, f.TransactionFilter, before, after, bankPageSize)
	if err != nil {
		m.bankFailed("load your transactions", err)
		return
	}
	e := m.bankEmbed("🧾 Transactions", presentation.Gold)
	e.Description = "🟢 in • 🔴 out • 🟡 between your wallet and bank"
	if f.key != "all" {
		e.Description = "**" + f.name + "**\n" + e.Description
	}
	if len(page.Items) == 0 {
		e.Description = "No transactions here yet."
		if f.key != "all" {
			e.Description = "No transactions of this kind yet: " + strings.ToLower(f.name) + "."
		}
	}
	for _, t := range page.Items {
		about := ""
		if strings.TrimSpace(t.Description) != "" {
			about = presentation.SafeName(t.Description, 120) + "\n"
		}
		embedField(e, strings.ReplaceAll(bankLine(t), "**", ""), about+presentation.Timestamp(t.CreatedAt, 'f')+" • Completed • #"+fmt.Sprint(t.ID), false)
	}
	options := make([]discordgo.SelectMenuOption, 0, len(bankFilters))
	for _, x := range bankFilters {
		options = append(options, discordgo.SelectMenuOption{Label: x.name, Value: x.key, Default: x.key == f.key})
	}
	rows := menuRow(moduleID(moduleModeUpdate, "bkfilt", m.scope.ServerID), "Show", options)
	newer := m.bankButton("◀️", "Newer", discordgo.SecondaryButton, "bkhist", f.key, "a", 0)
	older := m.bankButton("▶️", "Older", discordgo.SecondaryButton, "bkhist", f.key, "b", 0)
	newer.Disabled, older.Disabled = true, true
	if n := len(page.Items); n > 0 {
		if page.Newer {
			newer = m.bankButton("◀️", "Newer", discordgo.SecondaryButton, "bkhist", f.key, "a", page.Items[0].ID)
		}
		if page.Older {
			older = m.bankButton("▶️", "Older", discordgo.SecondaryButton, "bkhist", f.key, "b", page.Items[n-1].ID)
		}
	}
	m.show("", e, append(rows, buttonRow(newer, older, m.homeButton())...))
}

// --- rich list ------------------------------------------------------------------------------------------

func richLines(list []repository.RichEntry) []string {
	medals := map[int64]string{1: "🥇", 2: "🥈", 3: "🥉"}
	var lines []string
	for _, x := range list {
		place := medals[x.Position]
		if place == "" {
			place = fmt.Sprintf("**%d.**", x.Position)
		}
		lines = append(lines, fmt.Sprintf("%s **%s** • %s", place, presentation.SafeName(x.Name, 32), points(x.Balance)))
	}
	return lines
}

func bankRich(ctx context.Context, m *modulePress) {
	if player := m.bankPlayer(ctx); player != 0 {
		m.richScreen(ctx, player)
	}
}

func (m *modulePress) richScreen(ctx context.Context, player int64) {
	list, err := m.a.EconomyChannels.RichList(ctx, m.scope.GuildRowID, 10)
	if err != nil {
		m.bankFailed("load the rich list", err)
		return
	}
	acc, err := m.a.EconomyChannels.BankAccount(ctx, m.scope.GuildRowID, player)
	if err != nil {
		m.bankFailed("load your place", err)
		return
	}
	e := m.bankEmbed("📈 Rich list", presentation.Gold)
	e.Description = "Nobody has points yet."
	if len(list) > 0 {
		e.Description = strings.Join(richLines(list), "\n")
	}
	hide := m.bankButton("🙈", "Hide me", discordgo.SecondaryButton, "bkhide", 1)
	switch {
	case acc.Hidden:
		embedField(e, "Your place", "You're hidden, so nobody sees you on the list. Your net worth is "+pts(acc.NetWorth())+".", false)
		hide = m.bankButton("👁️", "Show me", discordgo.SecondaryButton, "bkhide", 0)
	case acc.Position == 0:
		embedField(e, "Your place", "You're not on the list yet. Your first points put you on it.", false)
	default:
		embedField(e, "Your place", fmt.Sprintf("Number **%s** with %s", presentation.FormatThousands(acc.Position), pts(acc.NetWorth())), false)
	}
	embedField(e, "What counts", "Wallet and bank together", false)
	m.show("", e, buttonRow(hide, m.homeButton()))
}

func bankHide(ctx context.Context, m *modulePress) {
	player := m.bankPlayer(ctx)
	if player == 0 {
		return
	}
	if err := m.a.EconomyChannels.HideFromRichList(ctx, m.scope.GuildRowID, player, m.text(0) == "1"); err != nil {
		m.bankFailed("change that", err)
		return
	}
	m.a.modulesChanged(m.scope.InstallationID, channelmodules.RichList)
	m.richScreen(ctx, player)
}

// --- bounties --------------------------------------------------------------------------------------------

func bankBounties(ctx context.Context, m *modulePress) {
	if !m.allows("BOUNTY") {
		m.trouble("🎯 Not available here", "Bounties aren't part of this server's plan.")
		return
	}
	s, err := m.a.EconomyChannels.Settings(ctx, m.scope.GuildRowID)
	if err != nil {
		m.bankFailed("load the bounties", err)
		return
	}
	list, err := m.a.Bounties.ListActive(ctx, m.scope.GuildRowID, 50)
	if err != nil {
		m.bankFailed("load the bounties", err)
		return
	}
	// Only what counts on a server of this bank.
	serves := map[int64]bool{0: true}
	for _, t := range m.bankServers() {
		serves[t.ServerID] = true
	}
	var here []repository.Bounty
	for _, b := range list {
		if serves[b.ServerID] {
			here = append(here, b)
		}
	}
	e := m.bankEmbed("🎯 Bounties", presentation.Crimson)
	e.Description = "Nobody is wanted right now."
	if len(here) > 0 {
		e.Description = joinLines(bountyLines(here), 2500)
	}
	embedField(e, "Collecting", "Kill a wanted player. The reward arrives in your wallet by itself when the server log shows the kill.", false)
	buttons := []discordgo.MessageComponent{}
	if s.PlayerBounties {
		buttons = append(buttons, m.bankButton("🎯", "Place a bounty", discordgo.DangerButton, "bkto", bankBounty), m.bankButton("📋", "Bounties I placed", discordgo.SecondaryButton, "bkmine"))
	}
	m.show("", e, buttonRow(append(buttons, m.homeButton())...))
}

func bankMyBounties(ctx context.Context, m *modulePress) {
	player := m.bankPlayer(ctx)
	if player == 0 {
		return
	}
	list, err := m.a.EconomyChannels.PlacedBounties(ctx, m.scope.GuildRowID, player, 10)
	if err != nil {
		m.bankFailed("load your bounties", err)
		return
	}
	e := m.bankEmbed("🎯 Bounties you placed", presentation.Crimson)
	e.Description = "You haven't placed a bounty yet."
	if len(list) > 0 {
		e.Description = joinLines(placedLines(list), 3500)
	}
	m.show("", e, buttonRow(m.bankButton("🎯", "All bounties", discordgo.SecondaryButton, "bkbty"), m.homeButton()))
}
