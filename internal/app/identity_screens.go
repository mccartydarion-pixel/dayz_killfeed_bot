package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/identitycard"
	"github.com/yourname/dayz-killfeed/internal/linking"
	"github.com/yourname/dayz-killfeed/internal/presentation"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The private screens of Account Link 2.0. Each reads where the member stands before it draws.

const (
	stageLine       = "**Step %d of 3** · %s"
	// recentlyFailed is how long after it was started a check that did not pass is what "Link My
	// Account" opens on: until half an hour after the last late line could have completed it.
	recentlyFailed  = linking.ChallengeFor + linking.LogGrace + 30*time.Minute
	identityLogRows = 10
)

// identityLinkScreen is where a member is in linking: a running check, a request with staff, their
// card, a passport to use, or the choice of platform.
func identityLinkScreen(ctx context.Context, m *identityPress) {
	o, err := m.a.Identity.Overview(ctx, m.c.GuildRowID, m.userID())
	if err != nil {
		m.busy("read your account", err)
		return
	}
	switch {
	case o.Challenge.Usable(time.Now()):
		m.checkScreen(o.Challenge)
		return
	case o.Challenge.Waiting(time.Now()):
		m.logScreen(o.Challenge)
		return
	case o.Review != nil:
		m.waitingScreen(o.Review)
		return
	case o.Challenge.Lapsed(time.Now()) && time.Since(o.Challenge.CreatedAt) < recentlyFailed && (o.Link == nil || o.Link.PlayerID != o.Challenge.PlayerID || !o.Link.Strong()):
		m.failedScreen(o.Challenge)
		return
	case o.Link != nil:
		m.card(ctx, o.Link, 0)
		return
	}
	for _, p := range o.Passports {
		if p.PlayerID > 0 {
			m.passportScreen(p)
			return
		}
	}
	identityPlatforms(ctx, m)
}

// identityPlatforms is stage one. A community on one platform is still asked to confirm it: the
// name rules differ.
func identityPlatforms(_ context.Context, m *identityPress) {
	list := m.platforms()
	if len(list) == 0 {
		m.show(m.embed("⚙️ No game server yet", presentation.Amber, "This community hasn't connected a DayZ server to Champion, so there are no players to link to. Staff can connect one from the Champion dashboard."), nil)
		return
	}
	e := m.embed("🔗 Link your account", presentation.Crimson, fmt.Sprintf(stageLine, 1, "Where do you play?")+"\nChoose the platform you use on "+serverList(m.c.Servers)+". Next you enter your name exactly as the game shows it.")
	var b []discordgo.MessageComponent
	for _, p := range list {
		icon := map[string]string{linking.PlatformPlayStation: "🎮", linking.PlatformXbox: "❎"}[p]
		b = append(b, iconButton(discordgo.Button{CustomID: identityID(moduleModeOpen, "form", p), Label: identityPlatform(p), Style: discordgo.PrimaryButton}, icon))
	}
	m.show(e, buttonRow(append(b, idButton("❔", "Help", discordgo.SecondaryButton, "uhelp"))...))
}

func identityForm(_ context.Context, m *identityPress) {
	p := m.platformArg(0)
	if p == "" {
		m.text(discord.ReplyButtonExpired)
		return
	}
	word, limit := nameWord(p), 16
	if p == linking.PlatformXbox {
		limit = 20
	}
	m.reply(replyModal, &discordgo.InteractionResponseData{CustomID: identityID(moduleModeUpdate, "find", p), Title: "Step 2 of 3 · Find your player", Components: buttonRow(
		discordgo.TextInput{CustomID: "name", Label: word, Placeholder: "Exactly as it appears in the game", Style: discordgo.TextInputShort, MinLength: 1, MaxLength: limit, Required: true})})
}

func (m *identityPress) typed() string {
	if m.i.Type != discordgo.InteractionModalSubmit {
		return ""
	}
	for _, c := range m.i.ModalSubmitData().Components {
		if row, ok := c.(*discordgo.ActionsRow); ok {
			for _, x := range row.Components {
				if in, ok := x.(*discordgo.TextInput); ok {
					return strings.TrimSpace(in.Value)
				}
			}
		}
	}
	return ""
}

// identityFind is stage two: the name against the players Champion has already recorded.
func identityFind(ctx context.Context, m *identityPress) {
	p := m.platformArg(0)
	if p == "" {
		m.text(discord.ReplyButtonExpired)
		return
	}
	name := m.typed()
	found, err := m.a.Identity.Find(ctx, m.c.GuildRowID, m.userID(), p, name)
	again := iconButton(discordgo.Button{CustomID: identityID(moduleModeOpen, "form", p), Label: "Try another name", Style: discordgo.PrimaryButton}, "✏️")
	change := idButton("🎮", "Change platform", discordgo.SecondaryButton, "other")
	var wrong *linking.WrongPlatformError
	switch {
	case errors.Is(err, linking.ErrInvalidUsername):
		rule := "A PSN Online ID has 3 to 16 letters, numbers, hyphens or underscores."
		if p == linking.PlatformXbox {
			rule = "An Xbox Gamertag has up to 12 characters, sometimes with # and a few digits after it."
		}
		m.show(m.embed("That isn't a "+nameWord(p), presentation.Amber, rule+"\nEnter the name the game shows, not your Discord name."), buttonRow(again, change))
		return
	case errors.As(err, &wrong):
		text := "That name plays on **" + identityPlatform(wrong.Other) + "** here, not on " + identityPlatform(p) + "."
		row := buttonRow(change, again)
		if m.supports(wrong.Other) {
			row = buttonRow(iconButton(discordgo.Button{CustomID: identityID(moduleModeOpen, "form", wrong.Other), Label: "Use " + identityPlatform(wrong.Other), Style: discordgo.PrimaryButton}, "🎮"), again)
		}
		m.show(m.embed("Different platform", presentation.Amber, text), row)
		return
	case errors.Is(err, linking.ErrPlayerNotFound):
		m.show(m.embed("🔍 Player not found", presentation.Amber, fmt.Sprintf("Champion has no player called **%s** yet.\n\n• Check the spelling, including any numbers.\n• If you're new, join %s and stay on for a few minutes, then try again.\n• If you changed your name, use the one the game shows now.", presentation.SafeName(name, 40), serverList(m.serversOn(p)))), buttonRow(again, change, idButton("❔", "Help", discordgo.SecondaryButton, "uhelp")))
		return
	case errors.Is(err, linking.ErrTooManyTries):
		m.tooMany("You've looked up a lot of names. Wait a few minutes and try again.")
		return
	case err != nil:
		m.busy("search for that name", err)
		return
	}
	if len(found) == 1 {
		m.matchScreen(found[0], p)
		return
	}
	var opts []discordgo.SelectMenuOption
	for n, f := range found {
		seen := "No visit recorded"
		if f.LastSeen != nil {
			seen = "Last seen " + f.LastSeen.UTC().Format("2 Jan 2006, 15:04") + " UTC"
		}
		opts = append(opts, discordgo.SelectMenuOption{Label: presentation.CleanName(fmt.Sprintf("%d. %s", n+1, f.Gamertag), 80), Description: seen, Value: fmt.Sprint(f.PlayerID)})
	}
	m.show(m.embed("Which one is you?", presentation.Crimson, "More than one player here has used this name. Choose the one that was on when you last played. The in-game check makes sure it's right."),
		append(menuRow(identityID(moduleModeUpdate, "pick", p), "Choose your player", opts), buttonRow(again)...))
}

func (m *identityPress) supports(p string) bool {
	for _, x := range m.platforms() {
		if x == p {
			return true
		}
	}
	return false
}

func identityPick(ctx context.Context, m *identityPress) {
	p := m.platformArg(0)
	player, err := m.a.Identity.Player(ctx, m.c.GuildRowID, m.num(1))
	if err != nil {
		m.busy("open that player", err)
		return
	}
	if p == "" || player == nil {
		m.text(discord.ReplyButtonExpired)
		return
	}
	m.matchScreen(*player, p)
}

// matchScreen is the start of stage three. A name that matches is only a match: nothing is linked
// here.
func (m *identityPress) matchScreen(f linking.IdentityPlayer, platform string) {
	text := fmt.Sprintf(stageLine, 3, "Prove it's you") + "\nChampion shows you four gestures and you make them in the game, in that order. No password needed. The gestures take about a minute. The result usually takes minutes, sometimes up to an hour, and you get a direct message."
	if f.HolderID != "" && f.HolderID != m.userID() {
		text += "\n\n⚠️ This account is linked to another member. If it is yours, make the check anyway: with that proof, staff can move it to you."
	}
	e := m.embed("✅ Player found", presentation.Gold, text)
	embedField(e, nameWord(platform), "**"+presentation.SafeName(f.Gamertag, 40)+"**", true)
	embedField(e, "Platform", identityPlatform(platform), true)
	if f.LastSeen != nil {
		embedField(e, "Last seen", fmt.Sprintf("<t:%d:R>", f.LastSeen.Unix()), true)
	}
	if note := m.gestureNote(platform); note != "" {
		embedField(e, "Good to know", note, false)
	}
	m.show(e, buttonRow(
		idButton("🛡️", "Start in-game check", discordgo.SuccessButton, "start", f.PlayerID, platform),
		idButton("🙋", "Ask staff instead", discordgo.SecondaryButton, "ask", f.PlayerID, platform),
		idButton("↩️", "Not me", discordgo.SecondaryButton, "other")))
}

// gestureNote warns when no server of the platform has ever logged a gesture, so nobody is sent to
// make gestures without knowing it may not register.
func (m *identityPress) gestureNote(platform string) string {
	for _, s := range m.serversOn(platform) {
		if s.EmotesSeen {
			return ""
		}
	}
	return "Champion hasn't seen a gesture in this server's log yet. If yours don't register, use **Ask staff instead**."
}

func identityStart(ctx context.Context, m *identityPress) {
	p := m.platformArg(1)
	if p == "" || m.num(0) <= 0 {
		m.text(discord.ReplyButtonExpired)
		return
	}
	c, err := m.a.Identity.Start(ctx, m.c.GuildRowID, m.userID(), m.num(0), p)
	if err != nil {
		m.refused("start the check", err)
		return
	}
	m.checkScreen(c)
}

// refused explains a rule that stopped a step; anything else is a fault on Champion's side.
func (m *identityPress) refused(what string, err error) {
	switch {
	case errors.Is(err, linking.ErrTooManyTries):
		m.tooMany("You've started a lot of checks or requests. Wait an hour and try again, or come back tomorrow if that doesn't help.")
	case errors.Is(err, linking.ErrTooManyChanges):
		m.tooMany("You've already proven different accounts today. For your protection the next change has to wait until tomorrow.")
	case errors.Is(err, linking.ErrReviewOpen):
		m.show(m.embed("🛡️ Staff are looking at it", presentation.Amber, "You have a request with this server's staff. Wait for their answer, or cancel it to start again."), buttonRow(idButton("👀", "Show request", discordgo.PrimaryButton, "check"), idButton("✖️", "Cancel request", discordgo.SecondaryButton, "cancel")))
	case errors.Is(err, linking.ErrPlayerNotFound):
		m.show(m.embed("Player not found", presentation.Amber, "That player is no longer in this server's records. Search again."), buttonRow(idButton("🔗", "Start again", discordgo.PrimaryButton, "other")))
	default:
		m.busy(what, err)
	}
}

func (m *identityPress) tooMany(text string) {
	m.show(m.embed("⏱️ That's a lot of tries", presentation.Amber, text), buttonRow(idButton("🪪", "My account", discordgo.SecondaryButton, "ume")))
}

func (m *identityPress) checkScreen(c *linking.Challenge) {
	var b strings.Builder
	for n, s := range c.Steps {
		g, _ := linking.GestureFor(s)
		mark, name := "▫️", g.Icon+" "+g.Label
		switch {
		case n < c.StepIndex:
			mark = "✅"
		case n == c.StepIndex:
			mark, name = "▶️", "**"+name+"**"
		}
		fmt.Fprintf(&b, "%s %d. %s\n", mark, n+1, name)
	}
	e := m.embed("🛡️ Prove it's you", presentation.Crimson, fmt.Sprintf(stageLine, 3, "In-game check for **"+presentation.SafeName(c.Gamertag, 40)+"**")+"\nJoin "+serverList(m.serversOn(c.Platform))+", stand still, and make these gestures from the gesture wheel, in this order:\n\n"+b.String())
	embedField(e, "Time", "Finish <t:"+fmt.Sprint(c.ExpiresAt.Unix())+":R>", true)
	embedField(e, "Progress", fmt.Sprintf("%d of %d seen", c.StepIndex, len(c.Steps)), true)
	embedField(e, "How it shows", "The server's log arrives in batches: usually within minutes, sometimes half an hour or more. Make all four in time and you're done, even if they don't show here yet. You get a direct message when it passes. A gesture in the wrong place starts the order again.", false)
	m.watch(c.ID)
	m.show(e, buttonRow(
		idButton("🔄", "Check progress", discordgo.PrimaryButton, "check"),
		idButton("🙋", "Ask staff instead", discordgo.SecondaryButton, "ask", c.PlayerID, c.Platform),
		idButton("✖️", "Cancel", discordgo.SecondaryButton, "cancel")))
}

// logScreen: the player's part is over, and lines of that time may still arrive.
func (m *identityPress) logScreen(c *linking.Challenge) {
	e := m.embed("⏳ Waiting for the server's log", presentation.Gold, "The time for gestures is over for **"+presentation.SafeName(c.Gamertag, 40)+"**. If you made all four, there is nothing more to do: you get a direct message as soon as they arrive.\n\nDidn't make them? Start over.")
	embedField(e, "Progress", fmt.Sprintf("%d of %d seen", c.StepIndex, len(c.Steps)), true)
	embedField(e, "Champion waits until", fmt.Sprintf("<t:%d:t>", c.ExpiresAt.Add(linking.LogGrace).Unix()), true)
	m.watch(c.ID)
	m.show(e, buttonRow(
		idButton("🔄", "Check again", discordgo.PrimaryButton, "check"),
		idButton("🔁", "Start over", discordgo.SecondaryButton, "start", c.PlayerID, c.Platform),
		idButton("🙋", "Ask staff instead", discordgo.SecondaryButton, "ask", c.PlayerID, c.Platform),
		idButton("✖️", "Cancel", discordgo.SecondaryButton, "cancel")))
}

func (m *identityPress) failedScreen(c *linking.Challenge) {
	title, text := "⌛ The check ran out of time", fmt.Sprintf("Champion saw %d of %d gestures before the time was up. Nothing was linked.", c.StepIndex, len(c.Steps))
	if c.Status == linking.ChallengeFailed {
		title, text = "The check didn't match", "The gestures came in a different order too many times. Nothing was linked."
	}
	if c.StepIndex == 0 && c.Wrong == 0 {
		text += "\n\nNone of your gestures reached Champion. Make sure you are on " + serverList(m.serversOn(c.Platform)) + " and playing as **" + presentation.SafeName(c.Gamertag, 40) + "**."
	}
	m.show(m.embed(title, presentation.Amber, text), buttonRow(
		idButton("🔁", "Try again", discordgo.PrimaryButton, "start", c.PlayerID, c.Platform),
		idButton("🙋", "Ask staff", discordgo.SecondaryButton, "ask", c.PlayerID, c.Platform),
		idButton("🎮", "Different account", discordgo.SecondaryButton, "other")))
}

func (m *identityPress) waitingScreen(r *linking.Review) {
	text := "This server's staff will check that **" + presentation.SafeName(r.Gamertag, 40) + "** is yours. You'll get a direct message when they answer."
	if r.Proven {
		text = "You proved that **" + presentation.SafeName(r.Gamertag, 40) + "** is yours. It's linked to another member, so this server's staff will confirm the move. You'll get a direct message when they answer."
	}
	e := m.embed("🛡️ With the staff", presentation.Gold, text)
	embedField(e, "Asked", fmt.Sprintf("<t:%d:R>", r.CreatedAt.Unix()), true)
	m.show(e, buttonRow(idButton("🔄", "Check again", discordgo.PrimaryButton, "check"), idButton("✖️", "Cancel request", discordgo.SecondaryButton, "cancel")))
}

func identityCancel(ctx context.Context, m *identityPress) {
	if err := m.a.Identity.Cancel(ctx, m.c.GuildRowID, m.userID()); err != nil {
		m.busy("cancel that", err)
		return
	}
	m.show(m.embed("Cancelled", presentation.Neutral, "Nothing was linked or changed."), buttonRow(idButton("🔗", "Link My Account", discordgo.PrimaryButton, "ulink"), idButton("❔", "Help", discordgo.SecondaryButton, "uhelp")))
}

func identityAskStaff(ctx context.Context, m *identityPress) {
	p := m.platformArg(1)
	if p == "" || m.num(0) <= 0 {
		m.text(discord.ReplyButtonExpired)
		return
	}
	r, err := m.a.Identity.AskStaff(ctx, m.c.GuildRowID, m.serversOn(p)[0].ServerID, m.userID(), m.num(0), p)
	if err != nil {
		m.refused("reach the staff", err)
		return
	}
	if !m.a.postIdentityReview(ctx, r) {
		_ = m.a.Identity.Cancel(ctx, m.c.GuildRowID, m.userID())
		m.noStaffChannel()
		return
	}
	m.waitingScreen(r)
}

func (m *identityPress) noStaffChannel() {
	m.show(m.embed("Staff can't be reached from here", presentation.Amber, "This server has no private staff channel set up for Champion, so your request was not sent. Contact the staff directly, or use the in-game check."), buttonRow(idButton("🔗", "Link My Account", discordgo.PrimaryButton, "ulink")))
}

func (m *identityPress) passportScreen(p linking.Passport) {
	name := "**" + presentation.SafeName(p.Gamertag, 40) + "**"
	if p.Trusted {
		m.show(m.embed("🛂 Your Identity Passport", presentation.Gold, "You proved on <t:"+fmt.Sprint(p.VerifiedAt.Unix())+":D> that "+name+" on "+identityPlatform(p.Platform)+" is yours, and that player is known here too. You can link it without another check.\n\nOnly the link is shared. Your stats, points and faction here stay separate from every other community."),
			buttonRow(idButton("🛂", "Use my passport", discordgo.SuccessButton, "pass", p.ID), idButton("🎮", "Different account", discordgo.SecondaryButton, "other")))
		return
	}
	m.show(m.embed("Is this still you?", presentation.Gold, "You linked "+name+" on "+identityPlatform(p.Platform)+" in another community. This community makes its own check, so prove it once here."),
		buttonRow(idButton("🛡️", "Start in-game check", discordgo.SuccessButton, "start", p.PlayerID, p.Platform), idButton("🎮", "Different account", discordgo.SecondaryButton, "other")))
}

func identityUsePassport(ctx context.Context, m *identityPress) {
	err := m.a.Identity.UsePassport(ctx, m.c.GuildRowID, m.userID(), m.num(0))
	switch {
	case errors.Is(err, linking.ErrPassportNotUsable):
		m.show(m.embed("The passport can't be used here", presentation.Amber, "It is too old, or the player belongs to someone else in this community. The in-game check still works."), buttonRow(idButton("🎮", "Link another way", discordgo.PrimaryButton, "other")))
	case err != nil:
		m.refused("use your passport", err)
	default:
		identityCardScreen(ctx, m)
	}
}

// --- the card ----------------------------------------------------------------------------------------------

func identityCardScreen(ctx context.Context, m *identityPress) {
	l, err := m.a.Identities.IdentityLink(ctx, m.c.GuildRowID, m.userID())
	if err != nil {
		m.busy("open your account", err)
		return
	}
	if l == nil {
		m.show(m.embed("You're not linked yet", presentation.Crimson, "Link your console account once, and your stats, rank, bank, faction and rewards here become yours."),
			buttonRow(idButton("🔗", "Link My Account", discordgo.DangerButton, "ulink"), idButton("❔", "Help", discordgo.SecondaryButton, "uhelp")))
		return
	}
	m.card(ctx, l, m.num(0))
}

// identityReference is the player's public reference. It names a row, not a person, and opens
// nothing.
func identityReference(playerID int64) string { return fmt.Sprintf("CHM-%06d", playerID) }

// card is the identity card for one server of the community: the chosen one, else the first where
// the player has been. Every line on it was read for this answer; what isn't there is left out.
func (m *identityPress) card(ctx context.Context, l *linking.IdentityLink, serverID int64) {
	var srv repository.IdentityServer
	var svc repository.IdentityServices
	choices := m.serversOn(l.Platform)
	for _, s := range choices {
		if serverID > 0 && s.ServerID != serverID {
			continue
		}
		got, err := m.a.Identities.Services(ctx, m.c.GuildRowID, s.ServerID, l.PlayerID, m.userID())
		if err != nil {
			m.busy("read your account", err)
			return
		}
		if srv.ServerID == 0 || got.SeenHere {
			srv, svc = s, got
		}
		if got.SeenHere {
			break
		}
	}
	card := identitycard.Card{Gamertag: l.Gamertag, Platform: identityPlatform(l.Platform), Reference: identityReference(l.PlayerID), Faction: svc.Faction, Proven: l.Strong()}
	e := m.embed("🪪 "+presentation.SafeName(l.Gamertag, 40), presentation.Gold, "")
	status := "✅ **Verified**"
	switch l.Method {
	case linking.MethodInGame:
		status += " · in the game"
	case linking.MethodStaff:
		status += " · by staff"
	case linking.MethodPassport:
		status += " · by passport"
	default:
		status = "🔗 **Linked** · before ownership checks existed"
	}
	if l.VerifiedAt != nil {
		status += fmt.Sprintf(" · <t:%d:D>", l.VerifiedAt.Unix())
	}
	e.Description = "<@" + m.userID() + ">\n" + status
	e.Thumbnail = &discordgo.MessageEmbedThumbnail{URL: m.i.Member.User.AvatarURL("128")}
	if srv.ServerID > 0 {
		card.Server = identityServerName(srv)
		var on []string
		if svc.SeenHere {
			on = append(on, fmt.Sprintf("⚔️ Stats · %d kills, %d deaths", svc.Kills, svc.Deaths))
		} else {
			on = append(on, "⚔️ Stats · start with your first visit")
		}
		if r := m.a.cardRanked(ctx, m.c.GuildRowID, srv.ServerID, l.PlayerID); r != nil {
			card.Tier, card.RP = r.Tier, r.RP
			on = append(on, "🏆 Ranked · "+string(r.Tier)+", "+presentation.FormatThousands(r.RP)+" RP")
		}
		if svc.HasPoints {
			on = append(on, "🏦 Bank and shop · open")
		}
		if svc.Faction != "" {
			on = append(on, "🛡️ Faction · "+presentation.SafeName(svc.Faction, 40))
		}
		embedField(e, "Connected on "+presentation.SafeName(card.Server, 60), strings.Join(on, "\n"), false)
	}
	embedField(e, "In this Discord", syncLines(l), false)
	var rows []discordgo.MessageComponent
	if len(choices) > 1 {
		var opts []discordgo.SelectMenuOption
		for _, s := range choices {
			opts = append(opts, discordgo.SelectMenuOption{Label: presentation.CleanName(identityServerName(s), 80), Value: fmt.Sprint(s.ServerID), Default: s.ServerID == srv.ServerID})
		}
		rows = append(rows, menuRow(identityID(moduleModeUpdate, "ume"), "Choose a server", opts)...)
	}
	rows = append(rows, buttonRow(
		iconButton(discordgo.Button{Label: "Launch Player Hub", Style: discordgo.LinkButton, URL: m.a.siteURL() + "/dashboard/player"}, "🧭"),
		iconButton(discordgo.Button{Label: "View Profile", Style: discordgo.LinkButton, URL: m.a.siteURL() + "/dashboard/player/profile"}, "👤"),
		idButton("⚙️", "Manage Account", discordgo.PrimaryButton, "manage"))...)
	var files []*discordgo.File
	if png := identityPicture(card); png != nil {
		e.Image = &discordgo.MessageEmbedImage{URL: "attachment://identity.png"}
		files = append(files, &discordgo.File{Name: "identity.png", ContentType: "image/png", Reader: bytes.NewReader(png)})
	}
	m.show(e, rows, files...)
}

var identityPictures = struct {
	sync.Mutex
	m map[identitycard.Card][]byte
}{m: map[identitycard.Card][]byte{}}

// identityPicture draws a card, or gives the one drawn before for exactly the same facts. nil
// leaves the message without a picture; its text says the same.
func identityPicture(c identitycard.Card) []byte {
	identityPictures.Lock()
	png := identityPictures.m[c]
	identityPictures.Unlock()
	if png != nil {
		return png
	}
	png, err := identitycard.Render(c)
	if err != nil {
		return nil
	}
	identityPictures.Lock()
	defer identityPictures.Unlock()
	if len(identityPictures.m) >= 64 {
		clear(identityPictures.m)
	}
	identityPictures.m[c] = png
	return png
}

// syncLines says what Discord shows of the link, from the last recorded attempt.
func syncLines(l *linking.IdentityLink) string {
	role := map[string]string{linking.RoleSyncAssigned: "✅ Verified role given", linking.RoleSyncFailed: "⚠️ Verified role not given yet. Champion keeps trying", linking.RoleSyncPending: "⏳ Verified role on its way"}[l.RoleSync]
	if role == "" {
		role = "▫️ No Verified role recorded"
	}
	nick := map[string]string{linking.SyncDone: "✅ Nickname matches your player", linking.SyncFailed: "⚠️ Nickname not changed yet. Champion keeps trying", linking.SyncPending: "⏳ Nickname on its way", linking.SyncSkipped: "▫️ Nickname left as it is: Discord doesn't let Champion change it"}[l.Nickname]
	if nick == "" {
		return role
	}
	return role + "\n" + nick
}

// --- management --------------------------------------------------------------------------------------------

// linkedOr is the member's link, or nil after showing them how to get one.
func (m *identityPress) linkedOr(ctx context.Context) *linking.IdentityLink {
	l, err := m.a.Identities.IdentityLink(ctx, m.c.GuildRowID, m.userID())
	if err != nil {
		m.busy("read your account", err)
		return nil
	}
	if l == nil {
		identityCardScreen(ctx, m)
	}
	return l
}

func identityManage(ctx context.Context, m *identityPress) { m.manage(ctx, "") }

func (m *identityPress) manage(ctx context.Context, note string) {
	l := m.linkedOr(ctx)
	if l == nil {
		return
	}
	e := m.embed("⚙️ Manage account", presentation.Gold, note)
	embedField(e, "Identity", fmt.Sprintf("**%s**\n%s · %s", presentation.SafeName(l.Gamertag, 40), firstOf(identityPlatform(l.Platform), "Platform not recorded"), identityReference(l.PlayerID)), true)
	proof := map[string]string{linking.MethodInGame: "✅ Proven in the game", linking.MethodStaff: "✅ Confirmed by staff", linking.MethodPassport: "✅ Proven with your passport"}[l.Method]
	if proof == "" {
		proof = "Linked by name only. Prove it once to protect it."
	}
	embedField(e, "Ownership", proof, true)
	embedField(e, "In this Discord", syncLines(l), false)
	if list, err := m.a.Identities.MyCommunities(ctx, m.userID()); err == nil && len(list) > 0 {
		for n := range list {
			list[n] = "• " + presentation.SafeName(list[n], 60)
		}
		embedField(e, "Communities you're linked in", strings.Join(list, "\n"), false)
	}
	first := []discordgo.MessageComponent{idButton("🔄", "Sync and repair", discordgo.PrimaryButton, "sync")}
	if p := l.Platform; !l.Strong() && m.supports(p) {
		first = append(first, idButton("🛡️", "Prove ownership", discordgo.SuccessButton, "start", l.PlayerID, p))
	}
	first = append(first, idButton("✏️", "Update identity", discordgo.SecondaryButton, "other"), idButton("📜", "Recent changes", discordgo.SecondaryButton, "log"))
	m.show(e, append(buttonRow(first...), buttonRow(idButton("🪪", "My card", discordgo.SecondaryButton, "ume"), idButton("❔", "Help", discordgo.SecondaryButton, "uhelp"), idButton("🔓", "Unlink", discordgo.DangerButton, "bye"))...))
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func identitySync(ctx context.Context, m *identityPress) {
	if m.linkedOr(ctx) == nil {
		return
	}
	err := m.a.Identity.Resync(ctx, m.c.GuildRowID, m.userID())
	switch {
	case errors.Is(err, linking.ErrTooManyTries):
		m.manage(ctx, "⏱️ You synced a moment ago. Below is where it stands.")
	case err != nil:
		m.manage(ctx, "⚠️ Not everything went through. What failed is marked below, and Champion tries it again by itself.")
	default:
		m.manage(ctx, "🔄 Synced. Stats, rank, bank and faction always follow your link, so they need no repair.")
	}
}

func identityLog(ctx context.Context, m *identityPress) {
	list, err := m.a.Identity.Events(ctx, m.c.GuildRowID, m.userID(), identityLogRows)
	if err != nil {
		m.busy("read your recent changes", err)
		return
	}
	words := map[string]string{"LINKED": "🔗 Linked", "UNLINKED": "🔓 Unlinked", "CHANGED": "✏️ Changed to", "CONFIRMED": "🛡️ Ownership proven for", "TRANSFERRED": "↪️ Moved to its proven owner:", "ASKED_STAFF": "🙋 Asked staff about", "STAFF_DENIED": "✖️ Staff declined"}
	var lines []string
	for _, ev := range list {
		w := words[ev.Event]
		if w == "" {
			w = "• " + strings.ToLower(strings.ReplaceAll(ev.Event, "_", " "))
		}
		line := fmt.Sprintf("%s **%s** · <t:%d:f>", w, presentation.SafeName(ev.Gamertag, 40), ev.At.Unix())
		if ev.ByStaff {
			line += " · by staff"
		}
		lines = append(lines, line)
	}
	text := strings.Join(lines, "\n")
	if text == "" {
		text = "Nothing has changed since Champion started keeping this list."
	}
	m.show(m.embed("📜 Recent changes", presentation.Neutral, text+"\n\nSomething here you didn't do? Tell this server's staff."), buttonRow(idButton("⚙️", "Back", discordgo.SecondaryButton, "manage")))
}

func identityUnlinkAsk(ctx context.Context, m *identityPress) {
	l := m.linkedOr(ctx)
	if l == nil {
		return
	}
	m.show(m.embed("🔓 Unlink "+presentation.SafeName(l.Gamertag, 40)+"?", presentation.Amber, "You lose access to this player's bank, shop, faction tools and Player Hub in this community, and your Verified role.\n\nNothing is deleted. The player keeps its stats, points, purchases and rank, and they are yours again when you link it again. Linking again needs the in-game check or staff."),
		buttonRow(idButton("🔓", "Yes, unlink", discordgo.DangerButton, "byeok", l.PlayerID), idButton("↩️", "Keep it", discordgo.SecondaryButton, "manage")))
}

func identityUnlinkDo(ctx context.Context, m *identityPress) {
	l := m.linkedOr(ctx)
	if l == nil {
		return
	}
	if l.PlayerID != m.num(0) { // an old message, about a player who was changed since
		m.text(discord.ReplyButtonExpired)
		return
	}
	if _, err := m.a.Identity.Unlink(ctx, m.c.GuildRowID, m.userID(), m.userID()); err != nil {
		m.busy("unlink your account", err)
		return
	}
	m.show(m.embed("🔓 Unlinked", presentation.Neutral, "**"+presentation.SafeName(l.Gamertag, 40)+"** is no longer linked to you here. Its history is kept."), buttonRow(idButton("🔗", "Link My Account", discordgo.PrimaryButton, "ulink")))
}

// --- help -------------------------------------------------------------------------------------------------

var identityProblems = []struct{ key, icon, label string }{
	{"find", "🔍", "Champion can't find my name"},
	{"platform", "🎮", "I chose the wrong platform"},
	{"wrong", "✏️", "I'm linked to the wrong player"},
	{"taken", "🛡️", "Someone else is linked to my account"},
	{"check", "⌛", "My gestures don't register"},
	{"role", "🎭", "My Verified role is missing"},
	{"stats", "📊", "My stats are missing"},
	{"hub", "🧭", "The Player Hub doesn't know me"},
}

func identityHelpScreen(ctx context.Context, m *identityPress) {
	o, err := m.a.Identity.Overview(ctx, m.c.GuildRowID, m.userID())
	if err != nil {
		m.busy("check your account", err)
		return
	}
	state := "You are **not linked** in this community yet."
	switch {
	case o.Challenge.Usable(time.Now()):
		state = "You have an **in-game check running**."
	case o.Challenge.Waiting(time.Now()):
		state = "Your in-game check is **waiting for the server's log**. You get a direct message when it passes."
	case o.Review != nil:
		state = "Your request is **with the staff**."
	case o.Link != nil && (o.Link.RoleSync == linking.RoleSyncFailed || o.Link.Nickname == linking.SyncFailed):
		state = "You are linked as **" + presentation.SafeName(o.Link.Gamertag, 40) + "**, but **Discord hasn't caught up**. Sync and repair fixes that."
	case o.Link != nil:
		state = "You are linked as **" + presentation.SafeName(o.Link.Gamertag, 40) + "** and everything Champion can check is in order."
	}
	var opts []discordgo.SelectMenuOption
	for _, p := range identityProblems {
		opts = append(opts, discordgo.SelectMenuOption{Label: p.label, Value: p.key, Emoji: &discordgo.ComponentEmoji{Name: p.icon}})
	}
	b := []discordgo.MessageComponent{idButton("🔗", "Link My Account", discordgo.PrimaryButton, "ulink")}
	if o.Link != nil {
		b = []discordgo.MessageComponent{idButton("🔄", "Sync and repair", discordgo.PrimaryButton, "sync"), idButton("⚙️", "Manage Account", discordgo.SecondaryButton, "manage")}
	}
	m.show(m.embed("❔ What's wrong?", presentation.Crimson, state+"\n\nChoose what you see and Champion checks it for you."), append(menuRow(identityID(moduleModeUpdate, "why"), "Choose a problem", opts), buttonRow(b...)...))
}

// identityWhy looks into one problem and offers the step that fixes it.
func identityWhy(ctx context.Context, m *identityPress) {
	o, err := m.a.Identity.Overview(ctx, m.c.GuildRowID, m.userID())
	if err != nil {
		m.busy("check your account", err)
		return
	}
	link := idButton("🔗", "Link My Account", discordgo.PrimaryButton, "ulink")
	search := idButton("🔍", "Search my name", discordgo.PrimaryButton, "other")
	repair := idButton("🔄", "Sync and repair", discordgo.PrimaryButton, "sync")
	back := idButton("↩️", "Other problem", discordgo.SecondaryButton, "uhelp")
	say := func(title, text string, b ...discordgo.MessageComponent) {
		m.show(m.embed(title, presentation.Gold, text), buttonRow(append(b, back)...))
	}
	key := m.arg(0)
	if o.Link == nil && (key == "wrong" || key == "role" || key == "stats" || key == "hub") {
		say("You're not linked yet", "That comes with the link. Link your account and your role, stats and Player Hub follow by themselves.", link)
		return
	}
	name := ""
	if o.Link != nil {
		name = "**" + presentation.SafeName(o.Link.Gamertag, 40) + "**"
	}
	switch key {
	case "find":
		say("🔍 Champion can't find my name", "Champion knows a player once they have been on "+serverList(m.c.Servers)+".\n\n• Join, stay on for a few minutes, then search again.\n• Use the name the game shows now, not an old one.\n• Check that you chose the right platform.", search)
	case "platform":
		say("🎮 Wrong platform", "Start again and choose the other platform. Nothing is linked until you pass the check, so nothing needs undoing.", search)
	case "wrong":
		say("✏️ Wrong player", "You are linked as "+name+". Find the right player and prove it's yours: the link then moves to it. Each player keeps its own stats and points; they are never mixed.", search)
	case "taken":
		say("🛡️ Someone else has my account", "Search for your name and make the in-game check. Only the person holding the controller can pass it, and with that proof the staff can move the account to you. Its stats and points stay with it.", search)
	case "check":
		text := "• The gestures must be made on " + serverList(m.c.Servers) + ", by the player you chose.\n• Stand still, with nothing else in progress.\n• The server writes its log in batches, usually within minutes, sometimes half an hour or more. Don't repeat them; you get a direct message when they count."
		seen := false
		for _, s := range m.c.Servers {
			seen = seen || s.EmotesSeen
		}
		if !seen {
			text += "\n\n⚠️ Champion has never seen a gesture in this server's log, so the check may not work here. Use **Ask staff instead** on the check."
		}
		say("⌛ Gestures don't register", text, idButton("🔄", "Open my check", discordgo.PrimaryButton, "ulink"))
	case "role":
		say("🎭 Verified role", syncLines(o.Link)+"\n\nSync and repair asks Discord for the role again. If it still fails, Champion's own role is too low in the server's role list, and only staff can fix that.", repair)
	case "stats":
		var lines []string
		for _, s := range m.serversOn(o.Link.Platform) {
			got, err := m.a.Identities.Services(ctx, m.c.GuildRowID, s.ServerID, o.Link.PlayerID, m.userID())
			if err != nil {
				m.busy("read your stats", err)
				return
			}
			line := "▫️ " + presentation.SafeName(identityServerName(s), 48) + ": never seen as " + name
			if got.SeenHere {
				line = fmt.Sprintf("✅ %s: %d kills, %d deaths", presentation.SafeName(identityServerName(s), 48), got.Kills, got.Deaths)
			}
			lines = append(lines, line)
		}
		say("📊 Missing stats", strings.Join(lines, "\n")+"\n\nStats are counted per server and from the player you're linked as. If you play under another name, update your identity.", idButton("✏️", "Update identity", discordgo.PrimaryButton, "other"))
	case "hub":
		say("🧭 Player Hub", "The Player Hub uses this same link. You are linked as "+name+", so sign in there with **this** Discord account ("+presentation.EscapeMarkdown(m.i.Member.User.Username)+") and choose **"+presentation.SafeName(m.c.Name, 60)+"** in its server menu.",
			iconButton(discordgo.Button{Label: "Open Player Hub", Style: discordgo.LinkButton, URL: m.a.siteURL() + "/dashboard/player"}, "🧭"))
	default:
		m.text(discord.ReplyButtonExpired)
	}
}
