package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/bounties"
	"github.com/yourname/dayz-killfeed/internal/channelmodules"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/presentation"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The seven economy channels. There is one currency per Discord server. A player spends from their
// wallet (player_points, through economy.Service and its ledger) and can put points away in the
// bank (bank.go); these channels show and use both, and add no other money next to them.

const (
	economyBalanceButton = "champion:economy:balance:v1"
)

func economyActions() map[string]moduleAction {
	const daily, send, bounty, rich = channelmodules.DailyRewards, channelmodules.MoneyTransfers, channelmodules.Bounties, channelmodules.RichList
	o, p, u := moduleModeOpen, moduleModePrivate, moduleModeUpdate
	return map[string]moduleAction{
		"daily":    {mode: p, typ: daily, run: claimDaily},
		"dailyget": {mode: p, typ: daily, run: showDaily},
		"dailyold": {mode: p, typ: daily, run: showDailyHistory},
		"send":     {mode: o, typ: send, run: openTransfer},
		"sendask":  {mode: p, typ: send, run: confirmTransfer},
		"sendok":   {mode: u, typ: send, run: doTransfer},
		"sendno":   {mode: u, typ: send, run: func(_ context.Context, m *modulePress) { m.say("Nothing was sent.") }},
		"sendold":  {mode: p, typ: send, run: showTransfers},
		"bty":      {mode: o, typ: bounty, run: openBounty},
		"btyask":   {mode: p, typ: bounty, run: confirmBounty},
		"btyok":    {mode: u, typ: bounty, run: doBounty},
		"btyno":    {mode: u, typ: bounty, run: func(_ context.Context, m *modulePress) { m.say("No bounty was placed.") }},
		"btyall":   {mode: p, typ: bounty, run: showBounties},
		"btymine":  {mode: p, typ: bounty, run: showMyBounties},
		"richme":   {mode: p, typ: rich, run: showMyRichPlace},
		"richhide": {mode: u, typ: rich, run: hideRich(true)},
		"richshow": {mode: u, typ: rich, run: hideRich(false)},
	}
}

func points(n int64) string { return presentation.FormatThousands(n) + " Champion Points" }

func amountRange(min, max int64) string {
	if max > 0 {
		return presentation.FormatThousands(min) + " to " + points(max)
	}
	return "from " + points(min)
}

// liveModules are the channel types switched on, allowed and connected for the scope's server.
func (a *App) liveModules(ctx context.Context, sc moduleScope) (map[string]string, error) {
	targets, err := a.ChannelModules.GuildTargets(ctx, sc.DiscordGuildID)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, t := range targets {
		if t.ServerID == sc.ServerID && t.Live() {
			out[t.Type.Key] = t.ChannelID
		}
	}
	return out, nil
}

// --- guide -----------------------------------------------------------------------------------------

func (a *App) economyGuidePanel(ctx context.Context, sc moduleScope) (discord.PanelContent, error) {
	set, err := a.Upgrades.Settings(ctx, sc.ServerID)
	if err != nil {
		return discord.PanelContent{}, err
	}
	challenges, err := a.Challenges.Settings(ctx, sc.ServerID)
	if err != nil {
		return discord.PanelContent{}, err
	}
	terr, err := a.Territory.Server(ctx, sc.ServerID)
	if err != nil {
		return discord.PanelContent{}, err
	}
	limits, err := a.EconomyChannels.Settings(ctx, sc.GuildRowID)
	if err != nil {
		return discord.PanelContent{}, err
	}
	live, err := a.liveModules(ctx, sc)
	if err != nil {
		return discord.PanelContent{}, err
	}
	in := func(key string) string {
		if id := live[key]; id != "" {
			return " in <#" + id + ">"
		}
		return ""
	}
	e := moduleEmbed(sc, "💰 How the economy works", presentation.Gold)
	e.Description = "This server's currency is **Champion Points**. Everyone starts at zero. You spend from your wallet and can save in the bank; both count on every DayZ server of this Discord server."
	earn := []string{"Kill a wanted player and collect the bounty on them" + in(channelmodules.Bounties) + ".", "Finish in the prizes of a competitive event."}
	if set.DailyLoginCredits > 0 {
		line := "Play each day: " + points(set.DailyLoginCredits)
		if set.DailyLoginStreakBonus > 0 {
			line += fmt.Sprintf(", plus %s for each day in a row (up to %d days)", presentation.FormatThousands(set.DailyLoginStreakBonus), dailyStreakCap)
		}
		earn = append(earn, line+in(channelmodules.DailyRewards)+".")
	}
	if challenges.Enabled {
		if challenges.DailyCount > 0 && challenges.DailyPoints > 0 {
			earn = append(earn, "Complete a daily challenge: "+points(challenges.DailyPoints)+".")
		}
		if challenges.WeeklyCount > 0 && challenges.WeeklyPoints > 0 {
			earn = append(earn, "Complete a weekly challenge: "+points(challenges.WeeklyPoints)+".")
		}
	}
	if terr.Settings.Enabled && terr.Settings.IncomePoints > 0 {
		earn = append(earn, "Hold a territory with your faction: "+points(terr.Settings.IncomePoints)+" a day for each.")
	}
	if r := set.SeasonRewards; r[0] > 0 || r[1] > 0 || r[2] > 0 {
		earn = append(earn, fmt.Sprintf("Finish a ranked season in the top three: %s, %s and %s points.", presentation.FormatThousands(r[0]), presentation.FormatThousands(r[1]), presentation.FormatThousands(r[2])))
	}
	embedField(e, "Earn points", "• "+strings.Join(earn, "\n• "), false)
	use := []string{}
	if _, ok := live[channelmodules.Bank]; ok {
		use = append(use, "Open your private bank"+in(channelmodules.Bank)+": balances, transfers, rewards and history.")
	}
	if _, ok := live[channelmodules.MoneyTransfers]; ok && limits.PlayerTransfers {
		line := "Send points to another player" + in(channelmodules.MoneyTransfers) + ", " + amountRange(limits.TransferMin, limits.TransferMax) + " at a time"
		if limits.TransferDailyLimit > 0 {
			line += ", " + presentation.FormatThousands(limits.TransferDailyLimit) + " a day at most"
		}
		use = append(use, line+".")
	}
	if _, ok := live[channelmodules.Bounties]; ok && limits.PlayerBounties {
		use = append(use, "Put a bounty on another player"+in(channelmodules.Bounties)+", "+amountRange(limits.BountyMin, limits.BountyMax)+".")
	}
	use = append(use, "Spend them in the server's shop when it has one.")
	embedField(e, "Use points", "• "+strings.Join(use, "\n• "), false)
	embedField(e, "Rules", "• Link your gamertag first; points belong to the player, not to the Discord account.\n• A balance never goes below zero.\n• Points sent to someone can't be taken back.\n• Points have no cash value.", false)
	embedField(e, "Commands", "`/economy balance` • `/economy history` • `/bounty list`", false)
	return discord.PanelContent{Embed: e, Components: buttonRow(discordgo.Button{CustomID: economyBalanceButton, Label: "My balance", Style: discordgo.PrimaryButton},
		discordgo.Button{CustomID: "champion:link:open:v1", Label: "Link my gamertag", Style: discordgo.SecondaryButton})}, nil
}

// --- daily rewards ---------------------------------------------------------------------------------------

func (a *App) dailyPanel(ctx context.Context, sc moduleScope) (discord.PanelContent, error) {
	set, err := a.Upgrades.Settings(ctx, sc.ServerID)
	if err != nil {
		return discord.PanelContent{}, err
	}
	e := moduleEmbed(sc, "🪙 Daily rewards", presentation.Gold)
	if set.DailyLoginCredits <= 0 {
		e.Description = "Daily rewards aren't set up on this server yet. The owner sets the amount in the Champion dashboard."
		return discord.PanelContent{Embed: e}, nil
	}
	e.Description = "Play on this server each day to earn points. The reward is paid by itself soon after Champion sees you on the server; **Claim today's reward** pays it at once."
	embedField(e, "Each day", points(set.DailyLoginCredits), true)
	if set.DailyLoginStreakBonus > 0 {
		embedField(e, "Streak bonus", fmt.Sprintf("+%s for each day in a row", presentation.FormatThousands(set.DailyLoginStreakBonus)), true)
		embedField(e, "Highest", fmt.Sprintf("%s from day %d", points(dailyReward(set.DailyLoginCredits, set.DailyLoginStreakBonus, dailyStreakCap)), dailyStreakCap), true)
	}
	embedField(e, "A new day starts", "At 00:00 UTC", true)
	return discord.PanelContent{Embed: e, Components: buttonRow(
		modButton(moduleModePrivate, "daily", sc.ServerID, "Claim today's reward", discordgo.SuccessButton),
		modButton(moduleModePrivate, "dailyget", sc.ServerID, "My streak", discordgo.SecondaryButton),
		modButton(moduleModePrivate, "dailyold", sc.ServerID, "My rewards", discordgo.SecondaryButton))}, nil
}

// dailyReference is the ledger reference of a player's reward for a day. The automatic payment
// (upgrade_daily.go) and the button share it, so a day is paid once whichever comes first.
func dailyReference(serverID int64, day time.Time) string {
	return fmt.Sprintf("reward:daily:%d:%s", serverID, day.Format("2006-01-02"))
}

func dailyDescription(streak int) string {
	if streak > 1 {
		return fmt.Sprintf("Daily play reward (%d days in a row)", streak)
	}
	return "Daily play reward"
}

func (m *modulePress) dailyState(ctx context.Context) (player int64, set repository.UpgradeSettings, day time.Time, streak int, ok bool) {
	if player = m.player(ctx); player == 0 {
		return
	}
	set, err := m.a.Upgrades.Settings(ctx, m.scope.ServerID)
	if err != nil {
		m.failed("load the daily reward", err)
		return
	}
	if set.DailyLoginCredits <= 0 {
		m.say("Daily rewards aren't set up on this server.")
		return
	}
	day = time.Now().UTC().Truncate(24 * time.Hour)
	days, err := m.a.Upgrades.PlayerPlayDays(ctx, m.scope.ServerID, player, day)
	if err != nil {
		m.failed("load the daily reward", err)
		return
	}
	return player, set, day, playStreak(days), true
}

func nextDay(day time.Time) string { return presentation.Timestamp(day.Add(24*time.Hour), 'R') }

func claimDaily(ctx context.Context, m *modulePress) {
	player, set, day, streak, ok := m.dailyState(ctx)
	if !ok {
		return
	}
	if streak == 0 {
		m.say("Champion hasn't seen you on the server today. Play first, then claim. The day ends " + nextDay(day) + ".")
		return
	}
	res, err := m.a.payDaily(ctx, m.scope.GuildRowID, player, dailyOffer{serverID: m.scope.ServerID, set: set, day: day, streak: streak})
	if err != nil {
		m.failed("pay the daily reward", err)
		return
	}
	if res.Duplicate {
		m.say(fmt.Sprintf("You already received today's reward: %s. The next one is available %s, once you've played.", points(res.Amount), nextDay(day)))
		return
	}
	text := fmt.Sprintf("🪙 %s added. Your balance is %s.", points(res.Amount), points(res.Balance))
	if streak > 1 {
		text += fmt.Sprintf(" That's %d days in a row.", streak)
	}
	m.say(text)
}

func showDaily(ctx context.Context, m *modulePress) {
	player, set, day, streak, ok := m.dailyState(ctx)
	if !ok {
		return
	}
	if streak == 0 {
		m.say(fmt.Sprintf("You haven't played today, so there is nothing to claim yet. Playing today pays at least %s. The day ends %s.", points(set.DailyLoginCredits), nextDay(day)))
		return
	}
	amount := dailyReward(set.DailyLoginCredits, set.DailyLoginStreakBonus, streak)
	paid, err := m.a.EconomyChannels.HasReward(ctx, m.scope.GuildRowID, player, dailyReference(m.scope.ServerID, day))
	if err != nil {
		m.failed("load the daily reward", err)
		return
	}
	text := fmt.Sprintf("You've played %s in a row. Today's reward: %s.", presentation.Plural(int64(streak), "day", "days"), points(amount))
	if paid {
		text += " You already have it; the next one is available " + nextDay(day) + ", once you've played."
	} else {
		text += " Press **Claim today's reward** to get it."
	}
	m.say(text)
}

func showDailyHistory(ctx context.Context, m *modulePress) {
	player := m.player(ctx)
	if player == 0 {
		return
	}
	list, err := m.a.EconomyChannels.Rewards(ctx, m.scope.GuildRowID, player, 14)
	if err != nil {
		m.failed("load your rewards", err)
		return
	}
	if len(list) == 0 {
		m.say("You have no daily reward yet.")
		return
	}
	var lines []string
	for _, x := range list {
		lines = append(lines, fmt.Sprintf("• %s • %s • %s", presentation.Timestamp(x.CreatedAt, 'D'), points(x.Amount), presentation.SafeName(x.Description, 60)))
	}
	e := m.answerEmbed("🪙 Your daily rewards", presentation.Gold)
	e.Description = joinLines(lines, 3000)
	m.show("", e, nil)
}

// --- transfers ----------------------------------------------------------------------------------------------

func (a *App) transfersPanel(ctx context.Context, sc moduleScope) (discord.PanelContent, error) {
	s, err := a.EconomyChannels.Settings(ctx, sc.GuildRowID)
	if err != nil {
		return discord.PanelContent{}, err
	}
	e := moduleEmbed(sc, "💸 Send points", presentation.Gold)
	if !s.PlayerTransfers {
		e.Description = "Players can't send each other points on this server right now."
		return discord.PanelContent{Embed: e}, nil
	}
	e.Description = "Send Champion Points to another player of this Discord server. You choose the gamertag and the amount, check both, and confirm. Points you sent can't be taken back."
	embedField(e, "At a time", amountRange(s.TransferMin, s.TransferMax), true)
	if s.TransferDailyLimit > 0 {
		embedField(e, "A day", "Up to "+points(s.TransferDailyLimit), true)
	}
	return discord.PanelContent{Embed: e, Components: buttonRow(
		modButton(moduleModeOpen, "send", sc.ServerID, "Send points", discordgo.PrimaryButton),
		modButton(moduleModePrivate, "sendold", sc.ServerID, "My transfers", discordgo.SecondaryButton),
		discordgo.Button{CustomID: economyBalanceButton, Label: "My balance", Style: discordgo.SecondaryButton})}, nil
}

func openTransfer(_ context.Context, m *modulePress) {
	m.form("Send points", "sendask",
		formField{id: "to", label: "Gamertag of the receiver", max: 40, required: true},
		formField{id: "amount", label: "Amount", hint: "A whole number, for example 500", max: 19, required: true})
}

func confirmTransfer(ctx context.Context, m *modulePress) {
	from := m.player(ctx)
	if from == 0 {
		return
	}
	amount, err := parsePoints(m.field("amount"))
	if err != nil {
		m.say("Write the amount as a whole number, for example 500.")
		return
	}
	to, ok := m.findPlayer(ctx, m.field("to"))
	if !ok {
		return
	}
	if to.PlayerID == from {
		m.say("You can't send points to yourself.")
		return
	}
	s, err := m.a.EconomyChannels.Settings(ctx, m.scope.GuildRowID)
	if err != nil {
		m.failed("prepare the transfer", err)
		return
	}
	if !s.PlayerTransfers {
		m.say(moneyErrorText(repository.ErrTransfersOff))
		return
	}
	if amount < s.TransferMin || (s.TransferMax > 0 && amount > s.TransferMax) {
		m.say("You can send " + amountRange(s.TransferMin, s.TransferMax) + " at a time.")
		return
	}
	balance, err := m.a.EconomyService.Balance(ctx, m.scope.GuildRowID, from)
	if err != nil {
		m.failed("prepare the transfer", err)
		return
	}
	if balance < amount {
		m.say("That's more than you have in your wallet. Your balance is " + points(balance) + "." + m.savedHint(ctx, from))
		return
	}
	e := m.answerEmbed("💸 Check the transfer", presentation.Amber)
	e.Description = fmt.Sprintf("Send **%s** to **%s**?\nThis can't be taken back.", points(amount), presentation.SafeName(to.Name, 32))
	embedField(e, "Your balance after it", points(balance-amount), true)
	// The key is Discord's id of this form: pressing Send twice, or Discord delivering the press
	// twice, carries the same key and moves the points once.
	m.show("", e, buttonRow(modButton(moduleModeUpdate, "sendok", m.scope.ServerID, "Send", discordgo.SuccessButton, to.PlayerID, amount, m.i.ID),
		modButton(moduleModeUpdate, "sendno", m.scope.ServerID, "Cancel", discordgo.SecondaryButton)))
}

// savedHint points out points in the bank when the wallet is short.
func (m *modulePress) savedHint(ctx context.Context, player int64) string {
	saved, err := m.a.EconomyService.Bank(ctx, m.scope.GuildRowID, player)
	if err != nil || saved <= 0 {
		return ""
	}
	return " You have " + points(saved) + " in the bank; withdraw them first."
}

func moneyErrorText(err error) string {
	switch {
	case errors.Is(err, repository.ErrInsufficientFunds):
		return "You don't have enough points for that."
	case errors.Is(err, repository.ErrTransferDailyLimit):
		return "That's over your daily limit for sending points. It starts again at 00:00 UTC."
	case errors.Is(err, repository.ErrTransferRange):
		return "That amount isn't allowed here. The limits may have changed; start again."
	case errors.Is(err, repository.ErrTransferPlayer):
		return "That player isn't on this Discord server's list anymore."
	case errors.Is(err, repository.ErrTransferSelf):
		return "You can't do that to yourself."
	case errors.Is(err, repository.ErrTransfersOff):
		return "Players can't send each other points on this server right now."
	case errors.Is(err, repository.ErrDepositsOff):
		return "This bank doesn't take deposits right now. You can always withdraw."
	case errors.Is(err, repository.ErrBankLimit):
		return "That's over the limit for one deposit or withdrawal. The limit may have changed."
	case errors.Is(err, repository.ErrInsufficientBank):
		return "You don't have that many points in the bank."
	case errors.Is(err, repository.ErrPlayerBountiesOff):
		return "Players can't place bounties on this server."
	case errors.Is(err, repository.ErrRequestMismatch):
		return discord.ReplyButtonExpired
	}
	return ""
}

const confirmationExpired = "This confirmation has expired. Nothing was changed; start again."

// confirmation reads "<player>:<amount>:<key>" from a confirmation button. One that is not fresh
// moves nothing any more, but still tells what became of it.
func (m *modulePress) confirmation() (player, amount int64, key string, fresh, ok bool) {
	if len(m.args) == 3 {
		player, amount, key = m.arg(0), m.arg(1), m.args[2]
	}
	if _, err := discordgo.SnowflakeTimestamp(key); err != nil || player <= 0 || amount <= 0 {
		m.say(confirmationExpired)
		return 0, 0, "", false, false
	}
	return player, amount, key, confirmFresh(key), true
}

// pay carries a confirmed payment out through do and reports whether it is in the books. An answer
// that got lost does not mean it failed, so the books are asked what became of the request before
// the player is told anything, and a retry is always the same request (docs/BANKING.md).
//
// do makes the payment, or with checkOnly looks up what became of it; settled is told that a
// payment found by that look-up was made by this press.
func (m *modulePress) pay(ctx context.Context, what string, fresh bool, do func(ctx context.Context, checkOnly bool) error, settled func()) bool {
	err := do(ctx, !fresh)
	if err == nil {
		return true
	}
	if errors.Is(err, repository.ErrRequestUnknown) { // only when the confirmation is too old
		m.say(confirmationExpired)
		return false
	}
	if moneyErrorText(err) == "" {
		slog.Warn("component=channel_modules", "event", "payment_uncertain", "what", what, "guild_id", m.scope.GuildRowID, "err", err.Error())
		check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err = do(check, true); err == nil {
			settled()
			return true
		}
	}
	switch text := moneyErrorText(err); {
	case text != "":
		m.say(text)
	case errors.Is(err, repository.ErrRequestUnknown):
		m.show("Your "+what+" didn't go through, and nothing was moved. You can safely try it again.", nil, m.sameButton())
	default:
		m.show("Champion can't tell yet whether your "+what+" went through. Wait a moment, then press Try again instead of starting over: it can never be carried out twice.", nil, m.sameButton())
	}
	return false
}

func doTransfer(ctx context.Context, m *modulePress) {
	to, amount, key, fresh, ok := m.confirmation()
	if !ok {
		return
	}
	from := m.player(ctx)
	if from == 0 {
		return
	}
	var t repository.PointTransfer
	if !m.pay(ctx, "transfer of "+points(amount), fresh, func(ctx context.Context, checkOnly bool) (err error) {
		t, err = m.a.EconomyChannels.Transfer(ctx, repository.TransferRequest{GuildID: m.scope.GuildRowID, ServerID: m.scope.ServerID, SenderID: from, RecipientID: to, Amount: amount, Key: key, CheckOnly: checkOnly})
		return err
	}, func() { t.Duplicate = false }) {
		return
	}
	if t.Duplicate {
		m.say(fmt.Sprintf("Already sent: %s to **%s**. Nothing was sent twice.", points(t.Amount), presentation.SafeName(t.RecipientName, 32)))
		return
	}
	slog.Info("component=channel_modules", "event", "points_transferred", "guild_id", m.scope.GuildRowID, "transfer_id", t.ID)
	m.a.modulesChanged(m.scope.InstallationID, channelmodules.RichList)
	m.say(fmt.Sprintf("💸 %s sent to **%s**. Your balance is %s.", points(t.Amount), presentation.SafeName(t.RecipientName, 32), points(t.SenderBalance)))
}

func showTransfers(ctx context.Context, m *modulePress) {
	player := m.player(ctx)
	if player == 0 {
		return
	}
	list, err := m.a.EconomyChannels.Transfers(ctx, m.scope.GuildRowID, player, 15)
	if err != nil {
		m.failed("load your transfers", err)
		return
	}
	if len(list) == 0 {
		m.say("You haven't sent or received points yet.")
		return
	}
	var lines []string
	for _, t := range list {
		line := fmt.Sprintf("➕ %s from **%s**", points(t.Amount), presentation.SafeName(t.SenderName, 32))
		if t.SenderID == player {
			line = fmt.Sprintf("➖ %s to **%s**", points(t.Amount), presentation.SafeName(t.RecipientName, 32))
		}
		lines = append(lines, line+" • "+presentation.Timestamp(t.CreatedAt, 'R'))
	}
	e := m.answerEmbed("💸 Your transfers", presentation.Gold)
	e.Description = joinLines(lines, 3000)
	m.show("", e, nil)
}

// --- bounties --------------------------------------------------------------------------------------------------

func bountyLines(list []repository.Bounty) []string {
	var out []string
	for _, b := range list {
		line := fmt.Sprintf("🎯 **%s** • %s", presentation.SafeName(b.TargetName, 32), points(b.RewardPoints))
		if b.ExpiresAt != nil {
			line += " • ends " + presentation.Timestamp(*b.ExpiresAt, 'R')
		}
		out = append(out, line)
	}
	return out
}

func (a *App) serverBounties(ctx context.Context, sc moduleScope, limit int) ([]repository.Bounty, error) {
	list, err := a.Bounties.ListActive(ctx, sc.GuildRowID, 200)
	if err != nil {
		return nil, err
	}
	out := list[:0]
	for _, b := range list {
		if (b.ServerID == 0 || b.ServerID == sc.ServerID) && len(out) < limit {
			out = append(out, b)
		}
	}
	return out, nil
}

func (a *App) bountiesPanel(ctx context.Context, sc moduleScope) (discord.PanelContent, error) {
	s, err := a.EconomyChannels.Settings(ctx, sc.GuildRowID)
	if err != nil {
		return discord.PanelContent{}, err
	}
	list, err := a.serverBounties(ctx, sc, 10)
	if err != nil {
		return discord.PanelContent{}, err
	}
	e := moduleEmbed(sc, "🎯 Bounties", presentation.Crimson)
	e.Description = "Kill a wanted player to collect the reward. It is paid by itself when the server log shows the kill, once per bounty."
	if len(list) == 0 {
		embedField(e, "Active bounties", "Nobody is wanted right now.", false)
	} else {
		embedField(e, "Active bounties", joinLines(bountyLines(list), presentation.LimitFieldValue), false)
	}
	buttons := []discordgo.MessageComponent{}
	if s.PlayerBounties {
		embedField(e, "Put a bounty on someone", fmt.Sprintf("You pay the reward when you place it, %s. After %s without a claim you get it back. You can't collect your own bounty.", amountRange(s.BountyMin, s.BountyMax), presentation.Plural(int64(s.BountyDays), "day", "days")), false)
		buttons = append(buttons, modButton(moduleModeOpen, "bty", sc.ServerID, "Place a bounty", discordgo.DangerButton))
	}
	buttons = append(buttons, modButton(moduleModePrivate, "btyall", sc.ServerID, "All bounties", discordgo.SecondaryButton))
	if s.PlayerBounties {
		buttons = append(buttons, modButton(moduleModePrivate, "btymine", sc.ServerID, "Bounties I placed", discordgo.SecondaryButton))
	}
	return discord.PanelContent{Embed: e, Components: buttonRow(buttons...)}, nil
}

func openBounty(_ context.Context, m *modulePress) {
	m.form("Place a bounty", "btyask",
		formField{id: "to", label: "Gamertag of the target", max: 40, required: true},
		formField{id: "amount", label: "Reward", hint: "A whole number, for example 1000", max: 19, required: true})
}

func confirmBounty(ctx context.Context, m *modulePress) {
	from := m.player(ctx)
	if from == 0 {
		return
	}
	s, err := m.a.EconomyChannels.Settings(ctx, m.scope.GuildRowID)
	if err != nil {
		m.failed("prepare the bounty", err)
		return
	}
	if !s.PlayerBounties {
		m.say(moneyErrorText(repository.ErrPlayerBountiesOff))
		return
	}
	amount, err := parsePoints(m.field("amount"))
	if err != nil {
		m.say("Write the reward as a whole number, for example 1000.")
		return
	}
	if amount < s.BountyMin || amount > bounties.MaxAmount || (s.BountyMax > 0 && amount > s.BountyMax) {
		m.say("A bounty can be " + amountRange(s.BountyMin, s.BountyMax) + ".")
		return
	}
	target, ok := m.findPlayer(ctx, m.field("to"))
	if !ok {
		return
	}
	if target.PlayerID == from {
		m.say("You can't put a bounty on yourself.")
		return
	}
	balance, err := m.a.EconomyService.Balance(ctx, m.scope.GuildRowID, from)
	if err != nil {
		m.failed("prepare the bounty", err)
		return
	}
	if balance < amount {
		m.say("That's more than you have in your wallet. Your balance is " + points(balance) + "." + m.savedHint(ctx, from))
		return
	}
	e := m.answerEmbed("🎯 Check the bounty", presentation.Amber)
	e.Description = fmt.Sprintf("Put **%s** on **%s** for %s?\nThe points leave your balance now. You get them back if nobody collects.", points(amount), presentation.SafeName(target.Name, 32), presentation.Plural(int64(s.BountyDays), "day", "days"))
	embedField(e, "Your balance after it", points(balance-amount), true)
	m.show("", e, buttonRow(modButton(moduleModeUpdate, "btyok", m.scope.ServerID, "Place it", discordgo.DangerButton, target.PlayerID, amount, m.i.ID),
		modButton(moduleModeUpdate, "btyno", m.scope.ServerID, "Cancel", discordgo.SecondaryButton)))
}

func doBounty(ctx context.Context, m *modulePress) {
	target, amount, key, fresh, ok := m.confirmation()
	if !ok {
		return
	}
	from := m.player(ctx)
	if from == 0 {
		return
	}
	var b repository.Bounty
	var balance int64
	var duplicate bool
	request := bountyRequest{m.scope.GuildRowID, from, key}
	if !m.pay(ctx, "bounty of "+points(amount), fresh, func(ctx context.Context, checkOnly bool) (err error) {
		b, balance, duplicate, err = m.a.EconomyChannels.PlaceBounty(ctx, repository.PlayerBounty{GuildID: m.scope.GuildRowID, ServerID: m.scope.ServerID, PlacerID: from, TargetID: target, PlacerDiscordID: m.discordID(), Amount: amount, Reason: "Placed by a player", Key: key, CheckOnly: checkOnly})
		if err != nil && moneyErrorText(err) == "" {
			m.a.bountyNews.unsure(request)
		}
		return err
	}, func() { duplicate = false }) {
		return
	}
	m.announceBounty(request, b, duplicate)
	if duplicate {
		m.say("That bounty is already placed. Nothing was paid twice.")
		return
	}
	m.say(fmt.Sprintf("🎯 %s on **%s**. Your balance is %s.", points(b.RewardPoints), presentation.SafeName(b.TargetName, 32), points(balance)))
}

// announceBounty gives a player's bounty the same announcement and board update every other bounty
// gets, once: a repeat of the request is only announced when the first answer never came.
func (m *modulePress) announceBounty(request bountyRequest, b repository.Bounty, repeat bool) {
	if !m.a.bountyNews.due(request, repeat) {
		return
	}
	m.a.BountyService.Announce(bounties.Event{Kind: bounties.EventPlaced, GuildID: b.GuildID, ServerID: b.ServerID, Target: b.TargetName, Amount: b.RewardPoints})
	m.a.modulesChanged(m.scope.InstallationID, channelmodules.Bounties, channelmodules.RichList)
}

// bountyRequest is one player's confirmed bounty.
type bountyRequest struct {
	guild, player int64
	key           string
}

// bountyNews remembers which bounties were announced and which ended without an answer, so that one
// found in the books later is announced, and never twice. It is kept for a day in memory: after a
// restart a bounty found later is on its board but no longer announced.
type bountyNews struct {
	mu   sync.Mutex
	seen map[bountyRequest]bountyNewsState
}

type bountyNewsState struct {
	at        time.Time
	announced bool
}

const bountyNewsKept = 24 * time.Hour

func (n *bountyNews) set(q bountyRequest, announced bool) {
	now := time.Now()
	for k, s := range n.seen {
		if now.Sub(s.at) > bountyNewsKept {
			delete(n.seen, k)
		}
	}
	if n.seen == nil {
		n.seen = map[bountyRequest]bountyNewsState{}
	}
	n.seen[q] = bountyNewsState{at: now, announced: announced}
}

// unsure notes that nobody knows yet whether the bounty was placed.
func (n *bountyNews) unsure(q bountyRequest) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.seen[q].announced {
		n.set(q, false)
	}
}

// due reports whether a placed bounty is to be announced now, and counts it as announced.
func (n *bountyNews) due(q bountyRequest, repeat bool) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if s, known := n.seen[q]; s.announced || (repeat && !known) {
		return false
	}
	n.set(q, true)
	return true
}

func showBounties(ctx context.Context, m *modulePress) {
	list, err := m.a.serverBounties(ctx, m.scope, 50)
	if err != nil {
		m.failed("load the bounties", err)
		return
	}
	if len(list) == 0 {
		m.say("Nobody is wanted right now.")
		return
	}
	e := m.answerEmbed("🎯 Active bounties", presentation.Crimson)
	e.Description = joinLines(bountyLines(list), 3800)
	m.show("", e, nil)
}

func showMyBounties(ctx context.Context, m *modulePress) {
	player := m.player(ctx)
	if player == 0 {
		return
	}
	list, err := m.a.EconomyChannels.PlacedBounties(ctx, m.scope.GuildRowID, player, 15)
	if err != nil {
		m.failed("load your bounties", err)
		return
	}
	if len(list) == 0 {
		m.say("You haven't placed a bounty yet.")
		return
	}
	e := m.answerEmbed("🎯 Bounties you placed", presentation.Crimson)
	e.Description = joinLines(placedLines(list), 3500)
	m.show("", e, nil)
}

// placedLines describes the bounties a player paid for.
func placedLines(list []repository.PlacedBounty) []string {
	var lines []string
	for _, b := range list {
		state := ""
		switch b.Status {
		case repository.BountyActive:
			state = "active"
			if b.ExpiresAt != nil {
				state += ", ends " + presentation.Timestamp(*b.ExpiresAt, 'R')
			}
		case repository.BountyClaimed:
			state = "collected"
			if b.ClaimedBy != "" {
				state += " by **" + presentation.SafeName(b.ClaimedBy, 32) + "**"
			}
		default:
			state = "ended, your points are on their way back"
			if b.Refunded {
				state = "ended, points returned"
			}
		}
		lines = append(lines, fmt.Sprintf("• **%s** • %s • %s", presentation.SafeName(b.Target, 32), points(b.Amount), state))
	}
	return lines
}

// refundPlayerBounties pays back player-placed bounties that ended without a claim. It runs after
// the expiry sweep and has nothing to do on most runs.
func (a *App) refundPlayerBounties(ctx context.Context) {
	if a.EconomyChannels == nil {
		return
	}
	n, err := a.EconomyChannels.RefundBounties(ctx)
	if err != nil {
		slog.Warn("component=bounty", "msg", "bounty refund failed", "err", err.Error())
	}
	if n > 0 {
		slog.Info("component=bounty", "event", "bounties_refunded", "count", n)
	}
}

// --- rich list ----------------------------------------------------------------------------------------------------

func (a *App) richListPanel(ctx context.Context, sc moduleScope) (discord.PanelContent, error) {
	list, err := a.EconomyChannels.RichList(ctx, sc.GuildRowID, 10)
	if err != nil {
		return discord.PanelContent{}, err
	}
	e := moduleEmbed(sc, "📈 Rich list", presentation.Gold)
	if len(list) == 0 {
		e.Description = "Nobody has Champion Points yet."
	}
	if len(list) > 0 {
		e.Description = strings.Join(richLines(list), "\n")
	}
	embedField(e, "What counts", "Wallet and bank together", false)
	embedField(e, "Privacy", "Don't want to be listed? Press **My place** and hide yourself.", false)
	return discord.PanelContent{Embed: e, Components: buttonRow(modButton(moduleModePrivate, "richme", sc.ServerID, "My place", discordgo.SecondaryButton))}, nil
}

func showMyRichPlace(ctx context.Context, m *modulePress) {
	player := m.player(ctx)
	if player == 0 {
		return
	}
	x, hidden, err := m.a.EconomyChannels.RichListStanding(ctx, m.scope.GuildRowID, player)
	if err != nil {
		m.failed("load your place", err)
		return
	}
	hide := modButton(moduleModeUpdate, "richhide", m.scope.ServerID, "Hide me from the list", discordgo.SecondaryButton)
	switch {
	case hidden:
		m.show("You're hidden from the rich list.", nil, buttonRow(modButton(moduleModeUpdate, "richshow", m.scope.ServerID, "Show me again", discordgo.SecondaryButton)))
	case x.Position == 0:
		m.show("You have no Champion Points yet, so you're not on the list.", nil, buttonRow(hide))
	default:
		m.show(fmt.Sprintf("You're number **%s** with %s.", presentation.FormatThousands(x.Position), points(x.Balance)), nil, buttonRow(hide))
	}
}

func hideRich(hide bool) func(context.Context, *modulePress) {
	return func(ctx context.Context, m *modulePress) {
		player := m.player(ctx)
		if player == 0 {
			return
		}
		if err := m.a.EconomyChannels.HideFromRichList(ctx, m.scope.GuildRowID, player, hide); err != nil {
			m.failed("change that", err)
			return
		}
		m.a.modulesChanged(m.scope.InstallationID, channelmodules.RichList)
		if hide {
			m.say("You're hidden. Your name leaves the list within a few minutes.")
			return
		}
		m.say("You're back on the list.")
	}
}

// --- commands -----------------------------------------------------------------------------------------------------

func (a *App) economyCommandsPanel(ctx context.Context, sc moduleScope) (discord.PanelContent, error) {
	live, err := a.liveModules(ctx, sc)
	if err != nil {
		return discord.PanelContent{}, err
	}
	s, err := a.EconomyChannels.Settings(ctx, sc.GuildRowID)
	if err != nil {
		return discord.PanelContent{}, err
	}
	e := moduleEmbed(sc, "🤖 Economy commands", presentation.Neutral)
	e.Description = "Type these in any channel where you may use commands. Only you see the answer."
	embedField(e, "For everyone", strings.Join([]string{
		"`/economy balance` shows your Champion Points",
		"`/economy history` shows your latest transactions",
		"`/bounty list` shows who is wanted",
		"`/bounty status player:Survivor` shows the bounty on one player"}, "\n"), false)
	embedField(e, "For staff", strings.Join([]string{
		"`/economy balance player:Survivor` shows a player's balance",
		"`/economy credit player:Survivor amount:500 reason:Event prize` adds points",
		"`/economy debit player:Survivor amount:500` removes points",
		"`/bounty create player:Survivor points:1000 duration:24h` places a bounty",
		"`/bounty cancel id:12` cancels one"}, "\n"), false)
	var at []string
	add := func(key, text string) {
		if id := live[key]; id != "" {
			at = append(at, "<#"+id+"> "+text)
		}
	}
	add(channelmodules.Bank, "your private bank")
	add(channelmodules.DailyRewards, "claim your daily reward")
	add(channelmodules.MoneyTransfers, "send points")
	if s.PlayerBounties {
		add(channelmodules.Bounties, "place a bounty")
	} else {
		add(channelmodules.Bounties, "see who is wanted")
	}
	embedField(e, "With buttons", strings.Join(at, "\n"), false)
	return discord.PanelContent{Embed: e}, nil
}
