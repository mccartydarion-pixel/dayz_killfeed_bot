package discord

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/economy"
	"github.com/yourname/dayz-killfeed/internal/linking"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// VerifiedPlayerID extracts the player from a link record ONLY when the link is
// verified. A pending or rejected link also carries a PlayerID (the player the
// user asked to link), so using the id alone would let anyone read another
// player's private balance by merely requesting a link to them.
func VerifiedPlayerID(rec *linking.LinkRecord) (playerID int64, ok bool) {
	if rec == nil || rec.PlayerID == 0 || rec.Status != linking.StatusVerified {
		return 0, false
	}
	return rec.PlayerID, true
}

// PlayerLinks resolves a Discord user to the player they linked through the
// existing account-linking system (linking.LinkVerificationService), verified
// links only. The economy
// commands and panel buttons use it - there is no second identity system.
type PlayerLinks interface {
	LinkedPlayerID(ctx context.Context, guildRowID int64, discordUserID string) (playerID int64, linked bool)
}

// EconomyCommandHandler serves /economy:
//
//	balance [player]      own balance (via the linked account); another player's: admin only
//	history [player]      own recent transactions; another player's: admin only
//	credit  player amount [reason]   admin only
//	debit   player amount [reason]   admin only
//
// Every reply is ephemeral. Balances and histories are private: a player only ever
// sees their own; the public ECONOMY feed is separate and shows no balances beyond
// rewards. Admin means Administrator or Manage Server, as for the other admin
// commands. The acting admin is recorded on the ledger row (internal audit) and is
// never shown publicly.
type EconomyCommandHandler struct {
	economy *economy.Service
	players *repository.PlayerRepository
	guilds  GuildStore
	links   PlayerLinks
	// names and choices decide who a credit or debit goes to when the name is shared
	// (player_choice.go). names is players unless a test replaces it.
	names   PlayerNameLookup
	choices *PlayerChoices
}

func NewEconomyCommandHandler(svc *economy.Service, players *repository.PlayerRepository, guilds GuildStore, links PlayerLinks) *EconomyCommandHandler {
	h := &EconomyCommandHandler{economy: svc, players: players, guilds: guilds, links: links}
	if players != nil {
		h.names = players
	}
	return h
}

// SetPlayerChoices enables the menu that asks which player is meant when a credit or debit
// names one that several players carry. Without it such a command is refused.
func (h *EconomyCommandHandler) SetPlayerChoices(c *PlayerChoices) {
	if h != nil {
		h.choices = c
	}
}

func RegisterEconomyCommands(session CommandRegistrar, guildID string) error {
	applicationID, err := ApplicationID(session)
	if err != nil {
		return err
	}
	str := func(name, desc string, required bool) *discordgo.ApplicationCommandOption {
		return &discordgo.ApplicationCommandOption{Name: name, Description: desc, Type: discordgo.ApplicationCommandOptionString, Required: required}
	}
	sub := func(name, desc string, opts ...*discordgo.ApplicationCommandOption) *discordgo.ApplicationCommandOption {
		return &discordgo.ApplicationCommandOption{Name: name, Description: desc, Type: discordgo.ApplicationCommandOptionSubCommand, Options: opts}
	}
	amount := &discordgo.ApplicationCommandOption{Name: "amount", Description: "Champion Points", Type: discordgo.ApplicationCommandOptionInteger, Required: true, MinValue: floatPtr(1)}
	cmd := &discordgo.ApplicationCommand{Name: "economy", Description: "Champion Points balance and history", Options: []*discordgo.ApplicationCommandOption{
		sub("balance", "Show a balance (yours, or - for admins - another player's)", str("player", "Player name (admins only)", false)),
		sub("history", "Show recent transactions (yours, or - for admins - another player's)", str("player", "Player name (admins only)", false)),
		sub("credit", "Admin: add points to a player", str("player", "Player name", true), amount, str("reason", "Reason (kept in the audit log)", false)),
		sub("debit", "Admin: remove points from a player", str("player", "Player name", true), amount, str("reason", "Reason (kept in the audit log)", false)),
	}}
	_, err = session.ApplicationCommandCreate(applicationID, guildID, cmd)
	return err
}

func floatPtr(v float64) *float64 { return &v }

// Handle dispatches /economy. The decision logic lives in dispatch (which returns
// the reply text) so it can be exercised without a Discord session.
func (h *EconomyCommandHandler) Handle(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if h == nil || h.economy == nil || h.players == nil || h.guilds == nil || i == nil || i.Member == nil || i.Member.User == nil {
		respondEphemeral(s, i, ReplyIsUnavailable("The economy"))
		return
	}
	ctx := context.Background()
	_, guildRowID, err := h.guilds.GetGuild(ctx, i.GuildID)
	if err != nil || guildRowID == 0 {
		respondEphemeral(s, i, ReplyNotSetUp)
		return
	}
	data := i.ApplicationCommandData()
	if len(data.Options) == 0 {
		respondEphemeral(s, i, ReplyChooseSubcommand)
		return
	}
	respondPrivate(s, i, h.reply(ctx, i, guildRowID, data.Options[0]))
}

// reply is dispatch, plus the one answer that is more than text: the menu a credit or debit
// answers with when its player name is shared.
func (h *EconomyCommandHandler) reply(ctx context.Context, i *discordgo.InteractionCreate, guildRowID int64, sub *discordgo.ApplicationCommandInteractionDataOption) *discordgo.InteractionResponseData {
	if (sub.Name == "credit" || sub.Name == "debit") && isAdminInteraction(i) {
		return h.adjust(ctx, i, guildRowID, sub, sub.Name == "credit")
	}
	return &discordgo.InteractionResponseData{Content: h.dispatch(ctx, i, guildRowID, sub)}
}

// dispatch runs one subcommand and returns the (always ephemeral) reply. credit
// and debit are admin-only and refuse before touching anything else.
func (h *EconomyCommandHandler) dispatch(ctx context.Context, i *discordgo.InteractionCreate, guildRowID int64, sub *discordgo.ApplicationCommandInteractionDataOption) string {
	switch sub.Name {
	case "balance", "history":
		target := optionString(sub, "player")
		playerID, msg := h.resolveSelfOrTarget(ctx, i, guildRowID, target)
		if playerID == 0 {
			return msg
		}
		// A read is not held back, but the admin is told when the name is shared and which
		// player they are looking at.
		note := sharedNameNote(h.othersNamed(ctx, guildRowID, target))
		if sub.Name == "balance" {
			return h.balanceMessage(ctx, guildRowID, playerID) + note
		}
		return h.historyMessage(ctx, guildRowID, playerID) + note
	case "credit", "debit":
		if !isAdminInteraction(i) {
			return ReplyNeedsManageServer
		}
		return h.adjust(ctx, i, guildRowID, sub, sub.Name == "credit").Content
	}
	return ReplyChooseSubcommand
}

// resolveSelfOrTarget returns the player a balance/history request is about: the
// caller's own linked player, or - only for admins - the named player. On failure
// playerID is 0 and msg says why.
func (h *EconomyCommandHandler) resolveSelfOrTarget(ctx context.Context, i *discordgo.InteractionCreate, guildRowID int64, target string) (playerID int64, msg string) {
	target = strings.TrimSpace(target)
	if target != "" {
		if !isAdminInteraction(i) {
			return 0, "Only admins can look at another player's balance. Leave `player` empty to see your own."
		}
		id, err := h.players.FindByDisplayName(ctx, guildRowID, target)
		if err != nil {
			return 0, ReplyPlayerNotFound
		}
		return id, ""
	}
	if h.links == nil {
		return 0, "Account linking is not configured, so your balance cannot be looked up."
	}
	id, linked := h.links.LinkedPlayerID(ctx, guildRowID, i.Member.User.ID)
	if !linked {
		return 0, ReplyNotLinked("Link your PlayStation username first (use the Link panel), then try again.")
	}
	return id, ""
}

// othersNamed is how many other players of the guild carry name; 0 for an empty name (the
// caller's own linked player) and when it cannot be counted.
func (h *EconomyCommandHandler) othersNamed(ctx context.Context, guildRowID int64, name string) int {
	name = strings.TrimSpace(name)
	if h.names == nil || name == "" {
		return 0
	}
	matches, err := h.names.FindAllByDisplayName(ctx, guildRowID, name)
	if err != nil || len(matches) < 2 {
		return 0
	}
	return len(matches) - 1
}

func (h *EconomyCommandHandler) balanceMessage(ctx context.Context, guildRowID, playerID int64) string {
	return economyBalanceMessage(ctx, h.economy, guildRowID, playerID)
}

func (h *EconomyCommandHandler) historyMessage(ctx context.Context, guildRowID, playerID int64) string {
	return economyHistoryMessage(ctx, h.economy, guildRowID, playerID)
}

// economyBalanceMessage / economyHistoryMessage are shared by the command and the
// panel buttons so both render identically.
func economyBalanceMessage(ctx context.Context, svc *economy.Service, guildRowID, playerID int64) string {
	balance, err := svc.Balance(ctx, guildRowID, playerID)
	if err != nil {
		return ReplyCouldNot("load the balance")
	}
	bank, err := svc.Bank(ctx, guildRowID, playerID)
	if err != nil {
		return ReplyCouldNot("load the balance")
	}
	if bank > 0 {
		return fmt.Sprintf("💰 **Champion Points balance**\n\nWallet: **%s pts**\nBank: **%s pts**\nTogether: **%s pts**", formatAmount(balance), formatAmount(bank), formatAmount(balance+bank))
	}
	return fmt.Sprintf("💰 **Champion Points balance**\n\nBalance: **%s pts**", formatAmount(balance))
}

func economyHistoryMessage(ctx context.Context, svc *economy.Service, guildRowID, playerID int64) string {
	page, err := svc.History(ctx, guildRowID, playerID, economyHistoryShown, 0)
	if err != nil {
		return ReplyCouldNot("load the transactions")
	}
	if len(page.Items) == 0 {
		return "🧾 **Recent transactions**\n\n_No transactions yet._"
	}
	var b strings.Builder
	b.WriteString("🧾 **Recent transactions**\n")
	for _, it := range page.Items {
		sign, icon := "+", "➕"
		if it.Amount < 0 {
			sign, icon = "−", "➖"
		}
		mag := it.Amount
		if mag < 0 {
			mag = -mag
		}
		fmt.Fprintf(&b, "\n%s **%s%s** · %s", icon, sign, formatAmount(mag), it.Label)
		// Check for "no reason" first: sanitizeName maps an empty name to "Unknown".
		if strings.TrimSpace(it.Description) != "" {
			fmt.Fprintf(&b, " — %s", safeTrunc(sanitizeName(it.Description), 80))
		}
		fmt.Fprintf(&b, " · balance %s · <t:%d:R>", formatAmount(it.BalanceAfter), it.CreatedAt.Unix())
	}
	return b.String()
}

const economyHistoryShown = 10

// adjust credits or debits the named player. A name that one player carries is used as before.
// A name several players carry changes nothing: the reply is the menu of player_choice.go, and
// the ledger is written only after the admin picks one and the pick is checked again.
func (h *EconomyCommandHandler) adjust(ctx context.Context, i *discordgo.InteractionCreate, guildRowID int64, sub *discordgo.ApplicationCommandInteractionDataOption, credit bool) *discordgo.InteractionResponseData {
	text := func(s string) *discordgo.InteractionResponseData {
		return &discordgo.InteractionResponseData{Content: s}
	}
	name := strings.TrimSpace(optionString(sub, "player"))
	amount := optionInt(sub, "amount")
	reason := optionString(sub, "reason")
	actor := interactionMemberID(i)
	verb := map[bool]string{true: "credit", false: "debit"}[credit]
	apply := func(ctx context.Context, playerID int64) string {
		return h.applyAdjust(ctx, guildRowID, playerID, name, amount, reason, actor, credit)
	}
	if amount > economy.MaxAdminAmount || amount <= 0 {
		return text(apply(ctx, 0)) // refused on the amount alone, whoever the player is
	}
	target := resolveNamedPlayer(ctx, h.names, h.choices, i, guildRowID, name, fmt.Sprintf("%s **%s pts**", verb, formatAmount(amount)), true, apply)
	switch {
	case target.Refusal != "":
		return text(target.Refusal)
	case target.Menu != nil:
		return target.Menu
	}
	return text(apply(ctx, target.PlayerID))
}

// applyAdjust writes the adjustment for one player and returns the reply.
func (h *EconomyCommandHandler) applyAdjust(ctx context.Context, guildRowID, playerID int64, name string, amount int64, reason, actor string, credit bool) string {
	if amount > economy.MaxAdminAmount {
		// The same ceiling as the website's admin adjustment: the ledger's 1e15 is not an
		// amount one command should mint.
		return fmt.Sprintf("Use an amount of at most %s.", formatAmount(economy.MaxAdminAmount))
	}
	if amount <= 0 {
		return "Use a positive amount."
	}
	req := economy.Request{GuildID: guildRowID, PlayerID: playerID, Amount: amount, Description: reason, Actor: actor}
	var res economy.Result
	var err error
	if credit {
		res, err = h.economy.AdminCredit(ctx, req)
	} else {
		res, err = h.economy.AdminDebit(ctx, req)
	}
	switch {
	case err == nil:
		verb := "Credited"
		if !credit {
			verb = "Debited"
		}
		return fmt.Sprintf("%s **%s pts** %s %s. New balance: **%s pts**.", verb, formatAmount(req.Amount), map[bool]string{true: "to", false: "from"}[credit], sanitizeName(name), formatAmount(res.Balance))
	case errors.Is(err, economy.ErrInsufficientFunds):
		bal, _ := h.economy.Balance(ctx, guildRowID, playerID)
		return fmt.Sprintf("Insufficient balance: %s has **%s pts**, cannot remove %s.", sanitizeName(name), formatAmount(bal), formatAmount(req.Amount))
	case errors.Is(err, economy.ErrInvalidAmount):
		return "Use a positive amount."
	default:
		return ReplyCouldNot("apply the adjustment")
	}
}
