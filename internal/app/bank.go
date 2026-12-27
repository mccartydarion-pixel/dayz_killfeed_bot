package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/jackc/pgx/v5"

	"github.com/yourname/dayz-killfeed/internal/bankcard"
	"github.com/yourname/dayz-killfeed/internal/channelmodules"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/entitlements"
	"github.com/yourname/dayz-killfeed/internal/presentation"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The bank (docs/BANKING.md): one public terminal in the bank channel, and behind its button a
// private bank only the player sees. The private bank is one message that every button replaces, so
// it works like an app: nothing to retype and nothing to reopen.
//
// Nothing about a visit is kept in memory. Which screen, recipient and amount a button is about is
// in the button; who is asking always comes from Discord, and balances, limits and rewards are read
// from the database for every screen. So a restart, a second open bank or an old message can't show
// one player another's money or move an amount that isn't there.

const (
	bankMoveIn      = "d" // wallet to bank
	bankMoveOut     = "w" // bank to wallet
	bankSend        = "t" // to another player
	bankBounty      = "b" // onto another player
	bankMax         = "max"
	bankPageSize    = 5
	bankCardsKept   = 64
	bankCardsAtOnce = 4
)

// bankCardWait is how long an answer waits for its card picture. A card that isn't ready by then is
// added to the message when it is: the figures never wait for the picture.
var bankCardWait = 120 * time.Millisecond

func bankActions() map[string]moduleAction {
	const bank = channelmodules.Bank
	o, p, u := moduleModeOpen, moduleModePrivate, moduleModeUpdate
	set := map[string]moduleAction{
		"bkopen":  {mode: p, run: bankHome},
		"bkguide": {mode: p, run: bankGuide},
		"bk":      {mode: u, run: bankHome},
		"bkhelp":  {mode: u, run: bankGuide},
		// One flow for the four things that move points: <kind>[:player][:amount][:key].
		"bkto":    {mode: u, run: bankRecipient},
		"bkuser":  {mode: u, run: bankUserPicked},
		"bkpick":  {mode: u, run: bankAmount},
		"bkamt":   {mode: u, run: bankAmount},
		"bkask":   {mode: o, run: bankAsk},
		"bkname":  {mode: u, run: bankNameTyped},
		"bktyped": {mode: u, run: bankAmountTyped},
		"bkrev":   {mode: u, run: bankReview},
		"bkok":    {mode: u, run: bankConfirm},
		"bkst":    {mode: u, run: bankStatus},
		"bkday":   {mode: u, run: bankDaily},
		"bkclaim": {mode: u, run: bankClaim},
		"bkhist":  {mode: u, run: bankHistory},
		"bkfilt":  {mode: u, run: bankHistory},
		"bkrich":  {mode: u, run: bankRich},
		"bkhide":  {mode: u, run: bankHide},
		"bkbty":   {mode: u, run: bankBounties},
		"bkmine":  {mode: u, run: bankMyBounties},
	}
	for name, act := range set {
		run := act.run
		act.typ = bank
		act.run = func(ctx context.Context, m *modulePress) {
			m.a.bank.opened(m.discordID(), m.i.ID)
			run(ctx, m)
		}
		set[name] = act
	}
	return set
}

// bankState is what the process remembers for the bank: finished card pictures, and the last thing
// each member pressed. Losing it costs a redraw, nothing else.
type bankState struct {
	mu    sync.Mutex
	cards map[bankcard.Card][]byte
	signs map[string][]byte
	slots chan struct{}
	last  map[string]string // Discord member -> the interaction that drew their latest screen
}

func (b *bankState) opened(member, interaction string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.last == nil || len(b.last) > 20000 {
		b.last = map[string]string{}
	}
	b.last[member] = interaction
}

// current reports whether the member's latest screen is still the one this interaction drew.
func (b *bankState) current(member, interaction string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.last[member] == interaction
}

// card returns the picture of c, drawing it when it isn't at hand.
func (b *bankState) card(c bankcard.Card) ([]byte, error) {
	b.mu.Lock()
	if b.slots == nil {
		b.slots = make(chan struct{}, bankCardsAtOnce)
	}
	slots, png := b.slots, b.cards[c]
	b.mu.Unlock()
	if png != nil {
		return png, nil
	}
	slots <- struct{}{}
	defer func() { <-slots }()
	png, err := bankcard.Render(c)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cards == nil || len(b.cards) >= bankCardsKept {
		b.cards = map[bankcard.Card][]byte{}
	}
	b.cards[c] = png
	return png, nil
}

// sign returns the terminal's picture for a bank name.
func (b *bankState) sign(name string) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if png := b.signs[name]; png != nil {
		return png, nil
	}
	png, err := bankcard.RenderSign(name)
	if err != nil {
		return nil, err
	}
	if b.signs == nil || len(b.signs) >= 200 {
		b.signs = map[string][]byte{}
	}
	b.signs[name] = png
	return png, nil
}

// --- what every screen uses ------------------------------------------------------------------------

func pts(n int64) string { return presentation.FormatThousands(n) + " pts" }

func bankName(s repository.GuildEconomySettings) string {
	if name := strings.TrimSpace(s.BankName); name != "" {
		return presentation.CleanName(name, 40)
	}
	return "Champions Bank"
}

func iconButton(b discordgo.Button, icon string) discordgo.Button {
	b.Emoji = &discordgo.ComponentEmoji{Name: icon}
	return b
}

// bankButton leads to another screen of the same private message.
func (m *modulePress) bankButton(icon, label string, style discordgo.ButtonStyle, action string, args ...any) discordgo.Button {
	return iconButton(modButton(moduleModeUpdate, action, m.scope.ServerID, label, style, args...), icon)
}

func (m *modulePress) homeButton() discordgo.Button {
	return m.bankButton("🏠", "Home", discordgo.SecondaryButton, "bk")
}

func (m *modulePress) askButton(label string, args ...any) discordgo.Button {
	return iconButton(modButton(moduleModeOpen, "bkask", m.scope.ServerID, label, discordgo.SecondaryButton, args...), "⌨️")
}

// bankServers are the DayZ servers this bank serves: those of the Discord server with the bank on.
func (m *modulePress) bankServers() []repository.ModuleTarget {
	var out []repository.ModuleTarget
	for _, t := range m.targets {
		if t.Type.Key == channelmodules.Bank && t.Live() {
			out = append(out, t)
		}
	}
	return out
}

func (m *modulePress) serverName(id int64) string {
	if name := m.a.serverNameFunc(); name != nil {
		if n := strings.TrimSpace(name(id)); n != "" {
			return presentation.SafeName(n, 48)
		}
	}
	return "This server"
}

// allows reports whether the organization's plan includes a feature the bank can show.
func (m *modulePress) allows(route string) bool {
	return entitlements.RouteAllowed(entitlements.ForOrganization(m.scope.OrganizationID, m.scope.Plan), route)
}

func (m *modulePress) bankEmbed(title string, color int) *discordgo.MessageEmbed {
	e := &discordgo.MessageEmbed{Author: presentation.BrandAuthor("Banking"), Title: title, Color: color}
	server := ""
	if s := m.bankServers(); len(s) == 1 {
		server = m.scope.ServerName
	}
	e.Footer = presentation.Footer(server, "Only you can see this")
	return e
}

// bankPlayer is the presser's own player, or an answer that says how to link one.
func (m *modulePress) bankPlayer(ctx context.Context) int64 {
	id, err := m.a.Links.GetVerifiedPlayerByDiscord(ctx, m.scope.GuildRowID, m.discordID())
	switch {
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		m.bankFailed("open your account", err)
	case err != nil || id == 0:
		e := m.bankEmbed("🔗 Link your gamertag", presentation.Amber)
		e.Description = "Your account belongs to your player in the game, so the bank needs to know which one you are. Link your gamertag once, then open your bank. Points you already earned are waiting there."
		m.show("", e, buttonRow(iconButton(discordgo.Button{CustomID: "champion:link:open:v1", Label: "Link my gamertag", Style: discordgo.PrimaryButton}, "🔗"),
			m.bankButton("🔄", "I've linked it", discordgo.SecondaryButton, "bk")))
	default:
		return id
	}
	return 0
}

// trouble answers with what is wrong and the ways on from here. Home is always one of them.
func (m *modulePress) trouble(title, text string, ways ...discordgo.MessageComponent) {
	e := m.bankEmbed(title, presentation.Amber)
	e.Description = text
	m.show("", e, buttonRow(append(ways, m.homeButton())...))
}

// bankFailed is the answer when Champion itself could not do something that changes nothing.
func (m *modulePress) bankFailed(what string, err error) {
	slog.Warn("component=bank", "event", "screen_failed", "what", what, "guild_id", m.scope.GuildRowID, "err", err.Error())
	e := m.bankEmbed("⏳ The bank is busy", presentation.Amber)
	e.Description = "Champion couldn't " + what + " just now. Nothing was changed and your points are safe. Try again in a moment."
	m.show("", e, buttonRow(m.bankButton("🔄", "Try again", discordgo.PrimaryButton, "bk")))
}

// showCard answers like show, with the account's card in the embed. The card is drawn next to the
// answer; see bankCardWait.
func (m *modulePress) showCard(ctx context.Context, e *discordgo.MessageEmbed, rows []discordgo.MessageComponent, name string, acc repository.BankAccount) {
	ready := make(chan *discordgo.File, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("component=bank", "event", "card_panic", "panic", fmt.Sprint(r))
				ready <- nil
			}
		}()
		c := bankcard.Card{Bank: name, Player: acc.Name, Account: acc.PlayerID, Balance: acc.Bank, Wallet: acc.Wallet, Position: acc.Position}
		if r := m.a.cardRanked(ctx, m.scope.GuildRowID, m.scope.ServerID, acc.PlayerID); r != nil {
			c.Tier = r.Tier
		}
		png, err := m.a.bank.card(c)
		if err != nil {
			slog.Warn("component=bank", "event", "card_failed", "err", err.Error())
			ready <- nil
			return
		}
		h := fnv.New32a()
		_, _ = h.Write(png)
		ready <- &discordgo.File{Name: fmt.Sprintf("bank-card-%08x.png", h.Sum32()), ContentType: "image/png", Reader: bytes.NewReader(png)}
	}()
	picture := func(f *discordgo.File) *discordgo.MessageEmbed {
		with := *e
		with.Image = &discordgo.MessageEmbedImage{URL: "attachment://" + f.Name}
		return &with
	}
	select {
	case f := <-ready:
		if f == nil {
			m.show("", e, rows)
			return
		}
		m.send("", picture(f), rows, f)
	case <-time.After(bankCardWait):
		m.show("", e, rows)
		if m.later == nil {
			return
		}
		select {
		case f := <-ready:
			// Not over a screen the member has gone on to in the meantime.
			if f != nil && m.a.bank.current(m.discordID(), m.i.ID) {
				m.later([]*discordgo.MessageEmbed{picture(f)}, f)
			}
		case <-ctx.Done():
		}
	}
}

// --- the terminal and the guide --------------------------------------------------------------------

// bankPanel is the public terminal. It shows nobody's figures.
func (a *App) bankPanel(ctx context.Context, sc moduleScope) (discord.PanelContent, error) {
	s, err := a.EconomyChannels.Settings(ctx, sc.GuildRowID)
	if err != nil {
		return discord.PanelContent{}, err
	}
	live, err := a.liveModules(ctx, sc)
	if err != nil {
		return discord.PanelContent{}, err
	}
	e := moduleEmbed(sc, "🏦 "+presentation.EscapeMarkdown(bankName(s)), presentation.Gold)
	e.Author = presentation.BrandAuthor("Banking")
	e.Description = "Your private bank on this server. Press **Open my bank** to see your card, your balances and everything you can do with them. Only you see it."
	can := []string{"Move points between wallet and bank"}
	if s.PlayerTransfers {
		can = append(can, "Send points to another player")
	}
	can = append(can, "Claim your daily reward", "Look through your transactions", "See the rich list and the bounties")
	embedField(e, "Inside", "• "+strings.Join(can, "\n• "), false)
	if id := live[channelmodules.EconomyGuide]; id != "" {
		embedField(e, "Earn points", "<#"+id+">", true)
	}
	content := discord.PanelContent{Embed: e, Components: buttonRow(
		iconButton(modButton(moduleModePrivate, "bkopen", sc.ServerID, "Open my bank", discordgo.PrimaryButton), "🏦"),
		iconButton(modButton(moduleModePrivate, "bkguide", sc.ServerID, "Banking guide", discordgo.SecondaryButton), "📖"),
		iconButton(discordgo.Button{CustomID: "champion:link:open:v1", Label: "Link account", Style: discordgo.SecondaryButton}, "🔗"))}
	// The sign over the door. Without it the terminal works all the same.
	if png, err := a.bank.sign(bankName(s)); err != nil {
		slog.Warn("component=bank", "event", "sign_failed", "err", err.Error())
	} else {
		e.Image = &discordgo.MessageEmbedImage{URL: "attachment://" + bankSignFile}
		content.Files = []discord.PanelFile{{Name: bankSignFile, ContentType: "image/png", Data: png}}
	}
	return content, nil
}

const bankSignFile = "champions-bank.png"

func bankGuide(ctx context.Context, m *modulePress) {
	s, err := m.a.EconomyChannels.Settings(ctx, m.scope.GuildRowID)
	if err != nil {
		m.bankFailed("open the guide", err)
		return
	}
	e := m.bankEmbed("📖 Banking guide", presentation.Gold)
	e.Description = "You have two places for your Champion Points. Both are yours, both count for the rich list, and moving points between them costs nothing."
	embedField(e, "👛 Wallet", "What you spend: shop, transfers and bounties are paid from here, and everything you earn arrives here.", false)
	embedField(e, "🏦 Bank", "What you save. Points in the bank can't be spent by accident; withdraw them when you need them.", false)
	limits := "One deposit or withdrawal: no limit"
	if s.BankMoveMax > 0 {
		limits = "One deposit or withdrawal: up to " + pts(s.BankMoveMax)
	}
	if !s.BankDeposits {
		limits += "\nNew deposits are paused right now; withdrawals work"
	}
	if s.PlayerTransfers {
		limits += "\nOne transfer: " + bankRange(s.TransferMin, s.TransferMax)
		if s.TransferDailyLimit > 0 {
			limits += "\nTransfers in a day: up to " + pts(s.TransferDailyLimit)
		}
	}
	embedField(e, "Limits", limits+"\nFees: none", false)
	embedField(e, "Good to know", "• You always see a summary first. Nothing moves until you confirm.\n• Pressing a button twice never moves points twice.\n• Points sent to another player can't be taken back.\n• Every movement has a reference number. Staff can find it with that.", false)
	m.show("", e, buttonRow(m.bankButton("🏦", "Open my bank", discordgo.PrimaryButton, "bk"), iconButton(discordgo.Button{CustomID: "champion:link:open:v1", Label: "Link account", Style: discordgo.SecondaryButton}, "🔗")))
}

func bankRange(min, max int64) string {
	if max > 0 {
		return presentation.FormatThousands(min) + " to " + pts(max)
	}
	return "from " + pts(min)
}

// --- home ------------------------------------------------------------------------------------------

func bankHome(ctx context.Context, m *modulePress) {
	player := m.bankPlayer(ctx)
	if player == 0 {
		return
	}
	// The four parts don't depend on each other, so they are read side by side.
	var (
		wg   sync.WaitGroup
		acc  repository.BankAccount
		set  repository.GuildEconomySettings
		page repository.BankHistoryPage
		days []dailyOffer
		errs [4]error
	)
	wg.Add(4)
	go func() {
		defer wg.Done()
		acc, errs[0] = m.a.EconomyChannels.BankAccount(ctx, m.scope.GuildRowID, player)
	}()
	go func() { defer wg.Done(); set, errs[1] = m.a.EconomyChannels.Settings(ctx, m.scope.GuildRowID) }()
	go func() {
		defer wg.Done()
		page, errs[2] = m.a.EconomyChannels.BankHistory(ctx, m.scope.GuildRowID, player, repository.TransactionFilter{}, 0, 0, 3)
	}()
	go func() { defer wg.Done(); days, errs[3] = m.dailyOffers(ctx, player) }()
	wg.Wait()
	if err := errors.Join(errs[0], errs[1]); err != nil {
		m.bankFailed("open your account", err)
		return
	}
	e := m.bankEmbed("🏦 "+presentation.EscapeMarkdown(bankName(set)), presentation.Gold)
	e.Description = "Welcome, **" + presentation.SafeName(acc.Name, 32) + "**. Your account is linked and active."
	embedField(e, "Wallet", "**"+pts(acc.Wallet)+"**", true)
	embedField(e, "Bank", "**"+pts(acc.Bank)+"**", true)
	embedField(e, "Net worth", "**"+pts(acc.NetWorth())+"**", true)
	place := "Not on it yet"
	if acc.Hidden {
		place = "Hidden"
	} else if acc.Position > 0 {
		place = "Number " + presentation.FormatThousands(acc.Position)
	}
	embedField(e, "Rich list", place, true)
	embedField(e, "Daily reward", dailySummary(days, errs[3]), true)
	if servers := m.bankServers(); len(servers) > 1 {
		names := make([]string, 0, len(servers))
		for _, t := range servers {
			names = append(names, m.serverName(t.ServerID))
		}
		embedField(e, "Counts on", joinLines(names, 300), false)
	}
	switch {
	case errs[2] != nil:
		slog.Warn("component=bank", "event", "recent_failed", "err", errs[2].Error())
		embedField(e, "Latest transactions", "Couldn't be loaded just now. Your balances above are up to date.", false)
	case len(page.Items) == 0:
		embedField(e, "Latest transactions", "None yet. Play, claim your daily reward or collect a bounty to start.", false)
	default:
		var lines []string
		for _, t := range page.Items {
			lines = append(lines, bankLine(t)+" • "+presentation.Timestamp(t.CreatedAt, 'R'))
		}
		embedField(e, "Latest transactions", strings.Join(lines, "\n"), false)
	}
	presentation.StampEmbed(e, time.Now()) // "last updated"
	first := []discordgo.MessageComponent{}
	if set.BankDeposits {
		first = append(first, m.bankButton("📥", "Deposit", discordgo.SuccessButton, "bkamt", bankMoveIn))
	}
	first = append(first, m.bankButton("📤", "Withdraw", discordgo.PrimaryButton, "bkamt", bankMoveOut))
	if set.PlayerTransfers {
		first = append(first, m.bankButton("💸", "Transfer", discordgo.PrimaryButton, "bkto", bankSend))
	}
	second := []discordgo.MessageComponent{
		m.bankButton("🎁", "Daily reward", discordgo.SecondaryButton, "bkday"),
		m.bankButton("🧾", "Transactions", discordgo.SecondaryButton, "bkhist"),
		m.bankButton("📈", "Rich list", discordgo.SecondaryButton, "bkrich"),
	}
	if m.allows("BOUNTY") {
		second = append(second, m.bankButton("🎯", "Bounties", discordgo.SecondaryButton, "bkbty"))
	}
	rows := append(buttonRow(first...), buttonRow(second...)...)
	rows = append(rows, buttonRow(m.bankButton("🔄", "Refresh", discordgo.SecondaryButton, "bk"), m.bankButton("❔", "Help", discordgo.SecondaryButton, "bkhelp"))...)
	m.showCard(ctx, e, rows, bankName(set), acc)
}
