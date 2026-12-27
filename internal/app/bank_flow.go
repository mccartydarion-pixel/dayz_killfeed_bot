package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/jackc/pgx/v5"

	"github.com/yourname/dayz-killfeed/internal/bounties"
	"github.com/yourname/dayz-killfeed/internal/channelmodules"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/presentation"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Moving points: deposit, withdraw, transfer and bounty are one flow. Choose who (transfer and
// bounty), choose how much, look at the summary, confirm, receipt. Every step reads the balances
// and limits again, and only the last one changes anything.
//
// The confirm button carries Discord's id of the press that opened its summary. That is the
// request's key: whatever happens afterwards (two quick presses, a lost answer, a restart), the
// same key moves the points once and can always be looked up.

type bankMoveKind struct {
	icon, name, verb string // "Deposit", "deposit"
	confirm, done    string
	toPlayer         bool
}

var bankKinds = map[string]bankMoveKind{
	bankMoveIn:  {icon: "📥", name: "Deposit", verb: "deposit", confirm: "Confirm deposit", done: "Deposit complete"},
	bankMoveOut: {icon: "📤", name: "Withdraw", verb: "withdraw", confirm: "Confirm withdrawal", done: "Withdrawal complete"},
	bankSend:    {icon: "💸", name: "Transfer", verb: "transfer", confirm: "Confirm transfer", done: "Transfer complete", toPlayer: true},
	bankBounty:  {icon: "🎯", name: "Place a bounty", verb: "put on a bounty", confirm: "Place the bounty", done: "Bounty placed", toPlayer: true},
}

// bankStep is what a screen of the flow works with.
type bankStep struct {
	kind string
	bankMoveKind
	acc    repository.BankAccount
	set    repository.GuildEconomySettings
	target repository.NamedPlayer // transfer and bounty only
}

// source is the pocket the points come from, and what it is called.
func (s bankStep) source() (int64, string) {
	if s.kind == bankMoveOut {
		return s.acc.Bank, "bank"
	}
	return s.acc.Wallet, "wallet"
}

// limits are the smallest and largest amount of one move; a largest of 0 is no limit.
func (s bankStep) limits() (int64, int64) {
	switch s.kind {
	case bankSend:
		return s.set.TransferMin, s.set.TransferMax
	case bankBounty:
		if s.set.BountyMax == 0 || s.set.BountyMax > bounties.MaxAmount {
			return s.set.BountyMin, bounties.MaxAmount
		}
		return s.set.BountyMin, s.set.BountyMax
	}
	return 1, s.set.BankMoveMax
}

// most is what the player can move at most right now.
func (s bankStep) most() int64 {
	have, _ := s.source()
	if _, top := s.limits(); top > 0 {
		have = min(have, top)
	}
	return have
}

// args are the button arguments that name this step's recipient (0: none).
func (s bankStep) args(more ...any) []any {
	return append([]any{s.kind, s.target.PlayerID}, more...)
}

// step loads the flow's step, or answers why it can't go on. player is the recipient or target.
func (m *modulePress) step(ctx context.Context, kind string, player int64) (bankStep, bool) {
	info, ok := bankKinds[kind]
	if !ok {
		m.trouble("🏦 That button is out of date", "Go back to your bank and start again. Nothing was changed.")
		return bankStep{}, false
	}
	s := bankStep{kind: kind, bankMoveKind: info}
	me := m.bankPlayer(ctx)
	if me == 0 {
		return s, false
	}
	var err error
	if s.set, err = m.a.EconomyChannels.Settings(ctx, m.scope.GuildRowID); err == nil {
		s.acc, err = m.a.EconomyChannels.BankAccount(ctx, m.scope.GuildRowID, me)
	}
	if err != nil {
		m.bankFailed("open your account", err)
		return s, false
	}
	closed := ""
	switch {
	case kind == bankMoveIn && !s.set.BankDeposits:
		closed = moneyErrorText(repository.ErrDepositsOff)
	case kind == bankSend && !s.set.PlayerTransfers:
		closed = moneyErrorText(repository.ErrTransfersOff)
	case kind == bankBounty && (!s.set.PlayerBounties || !m.allows("BOUNTY")):
		closed = moneyErrorText(repository.ErrPlayerBountiesOff)
	}
	if closed != "" {
		m.trouble(s.icon+" Not available here", closed)
		return s, false
	}
	if !s.toPlayer || player == 0 {
		return s, true
	}
	name, found, err := m.a.Economy.PlayerName(ctx, m.scope.GuildRowID, player)
	switch {
	case err != nil:
		m.bankFailed("look up that player", err)
	case !found:
		m.trouble("🔍 Player not found", "That player isn't on this Discord server's list.", m.otherPlayer(kind))
	case player == me && kind == bankSend:
		m.trouble("🔍 That's you", "You can't transfer points to yourself. To put them away, use **Deposit**.", m.otherPlayer(kind))
	case player == me:
		m.trouble("🔍 That's you", "You can't put a bounty on yourself.", m.otherPlayer(kind))
	default:
		s.target = repository.NamedPlayer{PlayerID: player, Name: name}
		return s, true
	}
	return s, false
}

func (m *modulePress) otherPlayer(kind string) discordgo.Button {
	return m.bankButton("👤", "Select another player", discordgo.PrimaryButton, "bkto", kind)
}

func (m *modulePress) changeAmount(s bankStep) discordgo.Button {
	return m.bankButton("✏️", "Change amount", discordgo.PrimaryButton, "bkamt", s.args()...)
}

// text is argument n as it was sent.
func (m *modulePress) text(n int) string {
	if n < len(m.args) {
		return m.args[n]
	}
	return ""
}

// --- who ---------------------------------------------------------------------------------------------

func bankRecipient(ctx context.Context, m *modulePress) {
	s, ok := m.step(ctx, m.text(0), 0)
	if !ok {
		return
	}
	if !s.toPlayer {
		m.trouble("🏦 That button is out of date", "Go back to your bank and start again. Nothing was changed.")
		return
	}
	e := m.bankEmbed(s.icon+" "+s.name, presentation.Gold)
	menu := "Pick a member of this Discord server"
	if s.kind == bankSend {
		e.Description = "Who gets the points? Pick them from this Discord server, or type their gamertag."
	} else {
		e.Description = "Who is wanted? Pick them from this Discord server, or type their gamertag.\nYou pay the reward now. If nobody collects it within " + presentation.Plural(int64(s.set.BountyDays), "day", "days") + ", you get it back."
	}
	embedField(e, "Your wallet", pts(s.acc.Wallet), true)
	low, high := s.limits()
	if s.kind == bankBounty && s.set.BountyMax == 0 {
		high = 0
	}
	embedField(e, "At a time", bankRange(low, high), true)
	rows := buttonRow(discordgo.SelectMenu{MenuType: discordgo.UserSelectMenu, CustomID: moduleID(moduleModeUpdate, "bkuser", m.scope.ServerID, s.kind), Placeholder: menu})
	m.show("", e, append(rows, buttonRow(m.askButton("Type a gamertag", s.kind, 0, "name"), m.homeButton())...))
}

// bankUserPicked turns the picked Discord member into their player.
func bankUserPicked(ctx context.Context, m *modulePress) {
	kind := m.text(0)
	picked := m.picked()
	if len(picked) != 1 {
		bankRecipient(ctx, m)
		return
	}
	player, err := m.a.Links.GetVerifiedPlayerByDiscord(ctx, m.scope.GuildRowID, picked[0])
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		m.bankFailed("look up that member", err)
		return
	}
	if err != nil || player == 0 {
		m.trouble("🔗 No gamertag linked", "That member hasn't linked a gamertag yet, so they have no account to find this way. Ask them to press **Link account**, or type their gamertag.",
			m.otherPlayer(kind), m.askButton("Type a gamertag", kind, 0, "name"))
		return
	}
	m.amountScreen(ctx, kind, player)
}

func bankNameTyped(ctx context.Context, m *modulePress) {
	kind := m.text(0)
	name := strings.TrimSpace(strings.TrimPrefix(m.field("name"), "@"))
	again := m.askButton("Type it again", kind, 0, "name")
	found, err := m.a.Upgrades.FindPlayersByName(ctx, m.scope.GuildRowID, name)
	if err != nil {
		m.bankFailed("look up that player", err)
		return
	}
	if len(found) == 1 {
		m.amountScreen(ctx, kind, found[0].PlayerID)
		return
	}
	// No exact match, or several players with the same name: let the member point at one.
	var options []discordgo.SelectMenuOption
	seen := map[int64]bool{}
	add := func(id int64, name, about string) {
		if !seen[id] && len(options) < 25 {
			seen[id] = true
			options = append(options, discordgo.SelectMenuOption{Label: presentation.CleanName(name, 80), Value: strconv.FormatInt(id, 10), Description: about})
		}
	}
	for _, p := range found {
		about := "Not seen yet"
		if p.LastSeenAt != nil {
			about = "Last seen " + p.LastSeenAt.UTC().Format("2 Jan 2006 15:04") + " UTC"
		}
		add(p.PlayerID, p.Name, about)
	}
	if len(found) == 0 && len([]rune(name)) >= 2 {
		similar, err := m.a.Economy.PlayersLike(ctx, m.scope.GuildRowID, name, 25)
		if err != nil {
			m.bankFailed("look up that player", err)
			return
		}
		for _, p := range similar {
			add(p.PlayerID, p.Name, "")
		}
	}
	if len(options) == 0 {
		m.trouble("🔍 Player not found", "No player called **"+presentation.SafeName(name, 32)+"** has been seen on this Discord server's DayZ servers. Check the spelling, or pick them from the member list.", again, m.otherPlayer(kind))
		return
	}
	e := m.bankEmbed("🔍 Which player?", presentation.Gold)
	e.Description = "No player is called exactly **" + presentation.SafeName(name, 32) + "**. These come close:"
	if len(found) > 1 {
		e.Description = "Several players are called **" + presentation.SafeName(name, 32) + "**. Pick the right one; if you're not sure, ask them when they last played."
	}
	rows := menuRow(moduleID(moduleModeUpdate, "bkpick", m.scope.ServerID, kind), "Pick the player", options)
	m.show("", e, append(rows, buttonRow(again, m.homeButton())...))
}

// --- how much ------------------------------------------------------------------------------------------

func bankAmount(ctx context.Context, m *modulePress) { m.amountScreen(ctx, m.text(0), m.arg(1)) }

func (m *modulePress) amountScreen(ctx context.Context, kind string, player int64) {
	s, ok := m.step(ctx, kind, player)
	if !ok {
		return
	}
	if s.toPlayer && s.target.PlayerID == 0 {
		bankRecipient(ctx, m)
		return
	}
	have, pocket := s.source()
	low, high := s.limits()
	if have < low {
		m.nothingToMove(s, have, pocket, low)
		return
	}
	e := m.bankEmbed(s.icon+" "+s.name, presentation.Gold)
	switch kind {
	case bankMoveIn:
		e.Description = "How much do you want to put in the bank?"
	case bankMoveOut:
		e.Description = "How much do you want to take out of the bank?"
	case bankSend:
		e.Description = "How much do you want to send to **" + presentation.SafeName(s.target.Name, 32) + "**?"
	default:
		e.Description = "How much is **" + presentation.SafeName(s.target.Name, 32) + "** worth to you?"
	}
	embedField(e, "Your wallet", pts(s.acc.Wallet), true)
	embedField(e, "Your bank", pts(s.acc.Bank), true)
	if kind == bankBounty && s.set.BountyMax == 0 {
		high = 0
	}
	if low > 1 || high > 0 {
		embedField(e, "At a time", bankRange(low, high), true)
	}
	embedField(e, "Fee", "None", true)
	quick := []discordgo.MessageComponent{}
	most := s.most()
	for _, v := range s.set.BankShortcuts {
		b := modButton(moduleModeUpdate, "bkrev", m.scope.ServerID, presentation.FormatThousands(v), discordgo.SecondaryButton, s.args(v)...)
		b.Disabled = v > most || v < low
		quick = append(quick, b)
	}
	quick = append(quick, modButton(moduleModeUpdate, "bkrev", m.scope.ServerID, "Max • "+presentation.FormatThousands(most), discordgo.PrimaryButton, s.args(bankMax)...))
	last := []discordgo.MessageComponent{m.askButton("Other amount", kind, s.target.PlayerID, "amount")}
	if s.toPlayer {
		last = append(last, m.bankButton("👤", "Another player", discordgo.SecondaryButton, "bkto", kind))
	}
	m.show("", e, append(buttonRow(quick...), buttonRow(append(last, m.homeButton())...)...))
}

// nothingToMove answers when the pocket is empty, or below the smallest amount.
func (m *modulePress) nothingToMove(s bankStep, have int64, pocket string, low int64) {
	text := "Your " + pocket + " is empty, so there is nothing to " + s.verb + "."
	if have > 0 {
		text = fmt.Sprintf("You have %s in your %s. The smallest amount here is %s.", presentation.FormatThousands(have), pocket, presentation.FormatThousands(low))
	}
	var ways []discordgo.MessageComponent
	if s.kind != bankMoveOut && s.acc.Bank > 0 {
		text += " You do have " + presentation.FormatThousands(s.acc.Bank) + " in the bank; withdraw first."
		if s.kind == bankMoveIn {
			text = "Your wallet is empty: all your points are in the bank already."
		}
		ways = append(ways, m.bankButton("📤", "Withdraw", discordgo.PrimaryButton, "bkamt", bankMoveOut))
	}
	if s.kind == bankMoveOut && s.acc.Wallet > 0 && s.set.BankDeposits {
		ways = append(ways, m.bankButton("📥", "Deposit", discordgo.PrimaryButton, "bkamt", bankMoveIn))
	}
	m.trouble(s.icon+" Nothing to "+s.verb, text, ways...)
}

// bankAsk opens the form for a typed amount or gamertag. Discord takes nothing but the form here,
// so it opens at once; what is typed is checked when it arrives.
func bankAsk(_ context.Context, m *modulePress) {
	kind, player := m.text(0), m.arg(1)
	info, ok := bankKinds[kind]
	if !ok {
		m.say(discord.ReplyButtonExpired)
		return
	}
	if m.text(2) == "name" {
		m.formAs(moduleModeUpdate, info.name, "bkname", []any{kind}, formField{id: "name", label: "Gamertag", hint: "The whole name, or a part of it", max: 40, required: true})
		return
	}
	m.formAs(moduleModeUpdate, info.name, "bktyped", []any{kind, player}, formField{id: "amount", label: "Amount", hint: "A whole number, for example 2500", max: 19, required: true})
}

func bankAmountTyped(ctx context.Context, m *modulePress) {
	amount, err := parsePoints(m.field("amount"))
	if err != nil {
		s := bankStep{kind: m.text(0), target: repository.NamedPlayer{PlayerID: m.arg(1)}}
		m.trouble("✏️ That isn't an amount", "Write a whole number above zero, for example 2500. Points have no decimals.", m.askButton("Type it again", s.kind, s.target.PlayerID, "amount"), m.changeAmount(s))
		return
	}
	m.reviewScreen(ctx, m.text(0), m.arg(1), amount)
}

// --- the summary ----------------------------------------------------------------------------------------

func bankReview(ctx context.Context, m *modulePress) {
	amount := int64(-1)
	if m.text(2) != bankMax {
		if amount = m.arg(2); amount <= 0 {
			m.trouble("🏦 That button is out of date", "Go back to your bank and start again. Nothing was changed.")
			return
		}
	}
	m.reviewScreen(ctx, m.text(0), m.arg(1), amount)
}

// reviewScreen shows what will happen. An amount below zero means everything that can be moved.
func (m *modulePress) reviewScreen(ctx context.Context, kind string, player, amount int64) {
	s, ok := m.step(ctx, kind, player)
	if !ok {
		return
	}
	if s.toPlayer && s.target.PlayerID == 0 {
		bankRecipient(ctx, m)
		return
	}
	if amount < 0 {
		amount = s.most()
	}
	if !m.amountFits(s, amount) {
		return
	}
	e := m.bankEmbed(s.icon+" Check and confirm", presentation.Amber)
	arrow := func(from, to int64) string { return pts(from) + " → **" + pts(to) + "**" }
	switch kind {
	case bankMoveIn:
		e.Description = "**" + pts(amount) + "** from your wallet into the bank."
		embedField(e, "Wallet", arrow(s.acc.Wallet, s.acc.Wallet-amount), true)
		embedField(e, "Bank", arrow(s.acc.Bank, s.acc.Bank+amount), true)
	case bankMoveOut:
		e.Description = "**" + pts(amount) + "** from the bank into your wallet."
		embedField(e, "Bank", arrow(s.acc.Bank, s.acc.Bank-amount), true)
		embedField(e, "Wallet", arrow(s.acc.Wallet, s.acc.Wallet+amount), true)
	case bankSend:
		e.Description = "**" + pts(amount) + "** to **" + presentation.SafeName(s.target.Name, 32) + "**. This can't be taken back."
		embedField(e, "Recipient", presentation.SafeName(s.target.Name, 32), true)
		embedField(e, "They get", pts(amount), true)
		embedField(e, "You pay", pts(amount), true)
		embedField(e, "Wallet", arrow(s.acc.Wallet, s.acc.Wallet-amount), true)
	default:
		e.Description = "**" + pts(amount) + "** on **" + presentation.SafeName(s.target.Name, 32) + "** for " + presentation.Plural(int64(s.set.BountyDays), "day", "days") + ". You get it back if nobody collects."
		embedField(e, "Wallet", arrow(s.acc.Wallet, s.acc.Wallet-amount), true)
	}
	embedField(e, "Fee", "None", true)
	embedField(e, "Confirm within", presentation.Plural(int64(moduleConfirmFor/time.Minute), "minute", "minutes"), true)
	m.show("", e, buttonRow(
		m.bankButton("✅", s.confirm, discordgo.SuccessButton, "bkok", s.args(amount, m.i.ID)...),
		m.bankButton("✏️", "Change amount", discordgo.SecondaryButton, "bkamt", s.args()...),
		m.bankButton("✖️", "Cancel", discordgo.SecondaryButton, "bk")))
}

// amountFits checks an amount against the balance and the limits, and answers when it doesn't fit.
func (m *modulePress) amountFits(s bankStep, amount int64) bool {
	have, pocket := s.source()
	low, high := s.limits()
	switch {
	case have < low:
		m.nothingToMove(s, have, pocket, low)
	case amount > have:
		m.notEnough(s, amount)
	case amount < low || (high > 0 && amount > high):
		if s.kind == bankBounty && s.set.BountyMax == 0 {
			high = 0
		}
		m.trouble("✏️ Outside the limits", "On this server one "+strings.ToLower(s.limitName())+" is "+bankRange(low, high)+". You entered "+presentation.FormatThousands(amount)+".", m.changeAmount(s))
	default:
		return true
	}
	return false
}

func (s bankStep) limitName() string {
	switch s.kind {
	case bankMoveIn:
		return "Deposit"
	case bankMoveOut:
		return "Withdrawal"
	case bankSend:
		return "Transfer"
	}
	return "Bounty"
}

func (m *modulePress) notEnough(s bankStep, amount int64) {
	have, pocket := s.source()
	where := ""
	if s.kind != bankMoveOut {
		where = " in your " + pocket
	}
	text := fmt.Sprintf("You have %s available%s, but you're attempting to %s %s. Enter a smaller amount.", presentation.FormatThousands(have), where, s.verb, presentation.FormatThousands(amount))
	ways := []discordgo.MessageComponent{m.changeAmount(s)}
	if s.toPlayer && s.acc.Bank > 0 && have+s.acc.Bank >= amount {
		text = fmt.Sprintf("You have %s available in your wallet, but you're attempting to %s %s. Enter a smaller amount, or withdraw some of the %s in your bank first.", presentation.FormatThousands(have), s.verb, presentation.FormatThousands(amount), presentation.FormatThousands(s.acc.Bank))
		ways = append(ways, m.bankButton("📤", "Withdraw", discordgo.SecondaryButton, "bkamt", bankMoveOut))
	}
	m.trouble("👛 Not enough points", text, ways...)
}

// --- carrying it out ----------------------------------------------------------------------------------------

// bankReceipt is a move that is in the books.
type bankReceipt struct {
	reference string
	at        time.Time
	repeat    bool
	bounty    repository.Bounty
}

// carryOut moves the points (or, with checkOnly, looks up what became of the request).
func (m *modulePress) carryOut(ctx context.Context, kind string, me, player, amount int64, key string, checkOnly bool) (bankReceipt, error) {
	guild, server := m.scope.GuildRowID, m.scope.ServerID
	ref := func(id int64) string { return fmt.Sprintf("#%d", id) }
	switch kind {
	case bankMoveIn, bankMoveOut:
		r, err := m.a.EconomyChannels.MoveBank(ctx, repository.BankRequest{GuildID: guild, ServerID: server, PlayerID: me, Deposit: kind == bankMoveIn, Amount: amount, Key: key, CheckOnly: checkOnly})
		return bankReceipt{reference: ref(r.LedgerID), at: r.CreatedAt, repeat: r.Duplicate}, err
	case bankSend:
		r, err := m.a.EconomyChannels.Transfer(ctx, repository.TransferRequest{GuildID: guild, ServerID: server, SenderID: me, RecipientID: player, Amount: amount, Key: key, CheckOnly: checkOnly})
		return bankReceipt{reference: ref(r.LedgerID), at: r.CreatedAt, repeat: r.Duplicate}, err
	}
	if len(m.bankServers()) > 1 {
		server = 0 // the bank serves all of them, so the bounty counts on all of them
	}
	b, _, repeat, err := m.a.EconomyChannels.PlaceBounty(ctx, repository.PlayerBounty{GuildID: guild, ServerID: server, PlacerID: me, TargetID: player, PlacerDiscordID: m.discordID(), Amount: amount, Reason: "Placed by a player", Key: key, CheckOnly: checkOnly})
	r := bankReceipt{reference: "Bounty " + ref(b.ID), at: time.Now(), repeat: repeat, bounty: b}
	if b.StartsAt != nil {
		r.at = *b.StartsAt
	}
	return r, err
}

// request reads "<kind>:<player>:<amount>:<key>" from a confirm or status button.
func (m *modulePress) request() (kind string, player, amount int64, key string, ok bool) {
	kind, player, amount, key = m.text(0), m.arg(1), m.arg(2), m.text(3)
	info, known := bankKinds[kind]
	_, err := discordgo.SnowflakeTimestamp(key)
	if ok = known && err == nil && amount > 0 && (player > 0) == info.toPlayer; !ok {
		m.trouble("🏦 That button is out of date", "Go back to your bank and start again. Nothing was changed.")
	}
	return
}

func bankConfirm(ctx context.Context, m *modulePress) {
	kind, player, amount, key, ok := m.request()
	if !ok {
		return
	}
	me := m.bankPlayer(ctx)
	if me == 0 {
		return
	}
	fresh := confirmFresh(key)
	r, err := m.carryOut(ctx, kind, me, player, amount, key, !fresh)
	switch {
	case err == nil:
		m.receipt(ctx, kind, me, player, amount, r)
	case errors.Is(err, repository.ErrRequestUnknown): // only when the confirmation is too old
		m.trouble("⌛ This confirmation has expired", "It was open for more than "+presentation.Plural(int64(moduleConfirmFor/time.Minute), "minute", "minutes")+", so it no longer counts. Nothing was moved.",
			m.bankButton("🔄", "Start again", discordgo.PrimaryButton, "bkamt", kind, player))
	case m.refused(ctx, kind, me, player, amount, err):
	default:
		m.uncertain(ctx, kind, me, player, amount, key, err)
	}
}

// refused answers a move the books turned down: nothing changed, and the reason is known.
func (m *modulePress) refused(ctx context.Context, kind string, me, player, amount int64, err error) bool {
	short := errors.Is(err, repository.ErrInsufficientFunds) || errors.Is(err, repository.ErrInsufficientBank)
	text := moneyErrorText(err)
	if !short && text == "" {
		return false
	}
	s := bankStep{kind: kind, bankMoveKind: bankKinds[kind], target: repository.NamedPlayer{PlayerID: player}}
	if short { // the balance changed since the summary: show the one that counts now
		if s.acc, err = m.a.EconomyChannels.BankAccount(ctx, m.scope.GuildRowID, me); err == nil {
			m.notEnough(s, amount)
			return true
		}
		text = "You don't have that many points anymore."
	}
	ways := []discordgo.MessageComponent{m.changeAmount(s)}
	if errors.Is(err, repository.ErrTransferPlayer) || errors.Is(err, repository.ErrTransferSelf) {
		ways = []discordgo.MessageComponent{m.otherPlayer(kind)}
	}
	m.trouble(s.icon+" That didn't go through", text+" Nothing was moved.", ways...)
	return true
}

// uncertain handles a move whose outcome is unknown: the database or the connection to it failed
// half-way. The books are asked first; the player is never told to simply try again while it could
// still have gone through.
func (m *modulePress) uncertain(ctx context.Context, kind string, me, player, amount int64, key string, cause error) {
	slog.Warn("component=bank", "event", "move_uncertain", "kind", kind, "guild_id", m.scope.GuildRowID, "err", cause.Error())
	check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	r, err := m.carryOut(check, kind, me, player, amount, key, true)
	if err == nil {
		m.receipt(check, kind, me, player, amount, r)
		return
	}
	if errors.Is(err, repository.ErrRequestUnknown) {
		m.trouble("⏳ The bank was interrupted", "Your "+strings.ToLower(bankStep{kind: kind}.limitName())+" of "+pts(amount)+" did not go through, and nothing was moved. You can safely try it again.",
			m.bankButton("🔄", "Try again", discordgo.PrimaryButton, "bkok", kind, player, amount, key))
		return
	}
	m.pending(kind, player, amount, key)
}

func (m *modulePress) pending(kind string, player, amount int64, key string) {
	e := m.bankEmbed("⏳ Checking your transaction", presentation.Amber)
	e.Description = "Champion can't reach the books right now, so it can't say yet whether this went through. Look at the status in a moment, before you do it again. It can never be carried out twice."
	embedField(e, bankStep{kind: kind}.limitName(), pts(amount), true)
	embedField(e, "Request", "`"+key+"`", true)
	embedField(e, "Still nothing after a few minutes?", "Give staff the request number above.", false)
	m.show("", e, buttonRow(m.bankButton("🔎", "View transaction status", discordgo.PrimaryButton, "bkst", kind, player, amount, key), m.homeButton()))
}

func bankStatus(ctx context.Context, m *modulePress) {
	kind, player, amount, key, ok := m.request()
	if !ok {
		return
	}
	me := m.bankPlayer(ctx)
	if me == 0 {
		return
	}
	r, err := m.carryOut(ctx, kind, me, player, amount, key, true)
	switch {
	case err == nil:
		m.receipt(ctx, kind, me, player, amount, r)
	case errors.Is(err, repository.ErrRequestUnknown):
		ways := []discordgo.MessageComponent{m.bankButton("🔄", "Start again", discordgo.PrimaryButton, "bkamt", kind, player)}
		m.trouble("🔎 It didn't go through", "The books have no record of this "+strings.ToLower(bankStep{kind: kind}.limitName())+" of "+pts(amount)+". Nothing was moved, so you can start again.", ways...)
	case m.refused(ctx, kind, me, player, amount, err):
	default:
		m.pending(kind, player, amount, key)
	}
}

// receipt shows a finished move with the balances as they are now, and tells the rest of Champion.
func (m *modulePress) receipt(ctx context.Context, kind string, me, player, amount int64, r bankReceipt) {
	info := bankKinds[kind]
	name := ""
	if info.toPlayer {
		name, _, _ = m.a.Economy.PlayerName(ctx, m.scope.GuildRowID, player)
	}
	if !r.repeat {
		slog.Info("component=bank", "event", "moved", "kind", kind, "guild_id", m.scope.GuildRowID, "reference", r.reference)
		switch kind {
		case bankSend:
			m.a.modulesChanged(m.scope.InstallationID, channelmodules.RichList)
		case bankBounty:
			// The same announcement and board update every other bounty gets.
			m.a.BountyService.Announce(bounties.Event{Kind: bounties.EventPlaced, GuildID: r.bounty.GuildID, ServerID: r.bounty.ServerID, Target: r.bounty.TargetName, Amount: r.bounty.RewardPoints})
			m.a.modulesChanged(m.scope.InstallationID, channelmodules.Bounties, channelmodules.RichList)
		}
	}
	e := m.bankEmbed("✅ "+info.done, presentation.Green)
	switch kind {
	case bankMoveIn:
		e.Description = "**" + pts(amount) + "** moved into the bank."
	case bankMoveOut:
		e.Description = "**" + pts(amount) + "** moved into your wallet."
	case bankSend:
		e.Description = "**" + pts(amount) + "** sent to **" + presentation.SafeName(name, 32) + "**."
	default:
		e.Description = "**" + pts(amount) + "** on **" + presentation.SafeName(name, 32) + "**."
	}
	if r.repeat {
		e.Description += "\nThis had already gone through. Nothing was moved twice."
	}
	acc, err := m.a.EconomyChannels.BankAccount(ctx, m.scope.GuildRowID, me)
	if err == nil {
		embedField(e, "Wallet", "**"+pts(acc.Wallet)+"**", true)
		embedField(e, "Bank", "**"+pts(acc.Bank)+"**", true)
		embedField(e, "Net worth", "**"+pts(acc.NetWorth())+"**", true)
	}
	embedField(e, "Fee", "None", true)
	embedField(e, "Reference", r.reference, true)
	embedField(e, "Time", presentation.Timestamp(r.at, 'f'), true)
	again := "Another " + strings.ToLower(bankStep{kind: kind}.limitName())
	next := m.bankButton(info.icon, again, discordgo.SecondaryButton, "bkamt", kind)
	if info.toPlayer {
		next = m.bankButton(info.icon, again, discordgo.SecondaryButton, "bkto", kind)
	}
	home := m.homeButton()
	home.Style = discordgo.PrimaryButton
	rows := buttonRow(home, next, m.bankButton("🧾", "Transactions", discordgo.SecondaryButton, "bkhist"))
	if err != nil {
		slog.Warn("component=bank", "event", "receipt_balance_failed", "err", err.Error())
		embedField(e, "Balances", "Go to **Home** to see your new balances.", false)
		m.show("", e, rows)
		return
	}
	set, err := m.a.EconomyChannels.Settings(ctx, m.scope.GuildRowID)
	if err != nil {
		m.show("", e, rows)
		return
	}
	m.showCard(ctx, e, rows, bankName(set), acc)
}
