package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/featureflags"
	"github.com/yourname/dayz-killfeed/internal/identitycard"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/linking"
	"github.com/yourname/dayz-killfeed/internal/presentation"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Account Link 2.0 in Discord (docs/ACCOUNT_LINK.md): one public panel in the link channel, and
// behind its buttons one private message that every step replaces. A button's ID reads
//
//	champion:id:<mode>:<action>[:argument…]
//
// and is only a hint of what was pressed. Who pressed, and in which Discord server, always comes
// from Discord; where the member stands is read from the database for every screen. So the buttons
// keep working after a restart and an old message can't do anything a new one couldn't.

const (
	identityPrefix = "champion:id:"
	identityLimit  = 12 * time.Second
	identityBrand  = "Identity Network"
)

// identityState is what the process remembers: the rollout map and the private messages that can
// still be updated while their check runs. Losing it costs a press on "Check progress".
type identityState struct {
	mu       sync.Mutex
	guilds   map[int64][]int64
	loadedAt time.Time
	live     map[int64]identityLive
}

type identityLive struct {
	i     *discordgo.InteractionCreate
	edit  func(*discordgo.InteractionResponseData)
	until time.Time
}

// identityOn reports whether a community uses the guided link: the rollout switch of any of its
// installations. Without it linking works exactly as before.
func (a *App) identityOn(ctx context.Context, guildRowID int64) bool {
	return a.guildFlagOn(ctx, guildRowID, featureflags.AccountLink)
}

// guildFlagOn reports whether any installation of a community has a rollout switch on.
func (a *App) guildFlagOn(ctx context.Context, guildRowID int64, flag string) bool {
	if a == nil || a.FeatureFlags == nil || a.Identities == nil || guildRowID <= 0 {
		return false
	}
	s := &a.identity
	s.mu.Lock()
	fresh := time.Since(s.loadedAt) < featureflags.DefaultTTL
	installations := s.guilds[guildRowID]
	s.mu.Unlock()
	if !fresh {
		loadCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		m, err := a.Identities.GuildInstallations(loadCtx)
		cancel()
		s.mu.Lock()
		if err == nil {
			s.guilds = m
		} else {
			slog.Warn("component=identity", "event", "rollout_load_failed", "err", err.Error())
		}
		s.loadedAt = time.Now() // a failed read keeps the last answer until the next try
		installations = s.guilds[guildRowID]
		s.mu.Unlock()
	}
	for _, id := range installations {
		if a.FeatureFlags.Enabled(id, flag, false) {
			return true
		}
	}
	return false
}

// startIdentity builds the service. It is on for nobody until a community's switch is set.
func (a *App) startIdentity(ctx context.Context) {
	if a.Identities == nil || a.LinkService == nil {
		return
	}
	trust := func(org int64) bool { return a.OwnerAccess != nil && a.OwnerAccess.Organization(org) }
	a.Identity = linking.NewIdentity(a.Identities, a.LinkService, a.identityOn, trust)
	a.Identity.OnChange(a.identityMoved)
	go a.Identity.Run(ctx)
}

// ObserveEmote implements killfeed.EmoteObserver. It only queues.
func (a *App) ObserveEmote(o killfeed.EmoteObservation) {
	a.Identity.Observe(linking.ObservedEmote{GuildID: o.GuildID, ServerID: o.ServerID, DayZID: o.DayZID, Emote: o.Emote, At: o.At})
}

func (a *App) registerIdentityRoutes(routes *discord.InteractionRouter) {
	routes.ComponentPrefix(identityPrefix+moduleModeOpen+":", discord.AckSelf, a.HandleIdentity)
	routes.ComponentPrefix(identityPrefix+moduleModePrivate+":", discord.AckPrivate, a.HandleIdentity)
	routes.ComponentPrefix(identityPrefix+moduleModeUpdate+":", discord.AckUpdate, a.HandleIdentity)
	routes.ModalPrefix(identityPrefix+moduleModeUpdate+":", discord.AckUpdate, a.HandleIdentity)
}

func identityID(mode, action string, args ...any) string {
	id := identityPrefix + mode + ":" + action
	for _, a := range args {
		id += ":" + fmt.Sprint(a)
	}
	return id
}

// identityPress is one press in a community that uses the guided link.
type identityPress struct {
	a     *App
	i     *discordgo.InteractionCreate
	mode  string
	args  []string
	c     *repository.IdentityCommunity
	reply func(kind string, data *discordgo.InteractionResponseData)
	// edit changes the message this press was answered with, later on.
	edit func(*discordgo.InteractionResponseData)
}

type identityAction struct {
	mode  string
	staff bool // checked against the request's own server in the action
	run   func(context.Context, *identityPress)
}

var identityActions = map[string]identityAction{}

func init() {
	o, p, u := moduleModeOpen, moduleModePrivate, moduleModeUpdate
	identityActions = map[string]identityAction{
		// The panel.
		"link": {mode: p, run: identityLinkScreen}, "me": {mode: p, run: identityCardScreen}, "help": {mode: p, run: identityHelpScreen},
		// The same screens from inside the private message.
		"ulink": {mode: u, run: identityLinkScreen}, "ume": {mode: u, run: identityCardScreen}, "uhelp": {mode: u, run: identityHelpScreen},
		"form": {mode: o, run: identityForm}, "find": {mode: u, run: identityFind}, "pick": {mode: u, run: identityPick},
		"other": {mode: u, run: identityPlatforms}, "start": {mode: u, run: identityStart}, "check": {mode: u, run: identityLinkScreen},
		"cancel": {mode: u, run: identityCancel}, "ask": {mode: u, run: identityAskStaff}, "pass": {mode: u, run: identityUsePassport},
		"manage": {mode: u, run: identityManage}, "sync": {mode: u, run: identitySync}, "log": {mode: u, run: identityLog},
		"bye": {mode: u, run: identityUnlinkAsk}, "byeok": {mode: u, run: identityUnlinkDo}, "why": {mode: u, run: identityWhy},
		"yes": {mode: u, staff: true, run: identityDecide}, "no": {mode: u, staff: true, run: identityDecide},
	}
}

func (a *App) HandleIdentity(s *discordgo.Session, i *discordgo.InteractionCreate) {
	a.runIdentity(i, "", identityReply(s, i), identityEdit(s, i))
}

func identityReply(s *discordgo.Session, i *discordgo.InteractionCreate) func(string, *discordgo.InteractionResponseData) {
	return func(kind string, data *discordgo.InteractionResponseData) {
		switch kind {
		case replyModal:
			_ = discord.RespondModal(s, i, data)
		case replyUpdate:
			discord.RespondUpdate(s, i, data)
		default:
			discord.RespondPrivate(s, i, data)
		}
	}
}

func identityEdit(s *discordgo.Session, i *discordgo.InteractionCreate) func(*discordgo.InteractionResponseData) {
	return func(data *discordgo.InteractionResponseData) {
		discord.ReviseReply(s, i, data)
	}
}

// guidedLink takes over a link button, form or command from before the guided link existed, in a
// community that uses it. It reports false, having done nothing, everywhere else.
func (a *App) guidedLink(s *discordgo.Session, i *discordgo.InteractionCreate, action string) bool {
	if i == nil || i.GuildID == "" || a.Guilds == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), modalLookupBudget)
	defer cancel()
	_, id, err := a.Guilds.GetGuild(ctx, i.GuildID)
	if err != nil || !a.identityOn(ctx, id) {
		return false
	}
	discord.DeferEphemeral(s, i)
	a.runIdentity(i, action, identityReply(s, i), identityEdit(s, i))
	return true
}

// runIdentity answers one press. as names the action when the press is not one of this feature's
// own buttons; it is then answered by a new private message.
func (a *App) runIdentity(i *discordgo.InteractionCreate, as string, reply func(string, *discordgo.InteractionResponseData), edit func(*discordgo.InteractionResponseData)) {
	if i == nil || i.GuildID == "" || i.Member == nil || i.Member.User == nil || i.Member.User.Bot {
		return
	}
	m := &identityPress{a: a, i: i, reply: reply, edit: edit, mode: moduleModePrivate}
	action := as
	if as == "" {
		id := ""
		switch i.Type {
		case discordgo.InteractionMessageComponent:
			id = i.MessageComponentData().CustomID
		case discordgo.InteractionModalSubmit:
			id = i.ModalSubmitData().CustomID
		}
		parts := strings.Split(strings.TrimPrefix(id, identityPrefix), ":")
		if len(parts) < 2 {
			m.text(discord.ReplyButtonExpired)
			return
		}
		m.mode, action, m.args = parts[0], parts[1], parts[2:]
	}
	act, ok := identityActions[action]
	if !ok || (as == "" && act.mode != m.mode) || a.Identity == nil {
		m.text(discord.ReplyButtonExpired)
		return
	}
	limit := identityLimit
	if m.mode == moduleModeOpen {
		limit = modalLookupBudget
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	c, err := a.Identities.Community(ctx, i.GuildID)
	if err != nil {
		m.busy("open your identity", err)
		return
	}
	if c == nil {
		m.text(discord.ReplyNotSetUp)
		return
	}
	m.c = c
	if !a.identityOn(ctx, c.GuildRowID) {
		m.show(m.embed("Account linking", presentation.Neutral, "This panel isn't in use here right now. Use the **Link** button below or `/link` instead."), buttonRow(discordgo.Button{CustomID: "champion:link:open:v1", Label: "Link my gamertag", Style: discordgo.PrimaryButton}))
		return
	}
	act.run(ctx, m)
}

// --- answering --------------------------------------------------------------------------------------------

func (m *identityPress) userID() string { return m.i.Member.User.ID }

func (m *identityPress) data(e *discordgo.MessageEmbed, rows []discordgo.MessageComponent, files ...*discordgo.File) *discordgo.InteractionResponseData {
	d := &discordgo.InteractionResponseData{Embeds: []*discordgo.MessageEmbed{}, Components: []discordgo.MessageComponent{}, Files: files, AllowedMentions: &discordgo.MessageAllowedMentions{}}
	if e != nil {
		d.Embeds = append(d.Embeds, e)
	}
	d.Components = append(d.Components, rows...)
	return d
}

func (m *identityPress) show(e *discordgo.MessageEmbed, rows []discordgo.MessageComponent, files ...*discordgo.File) {
	d, kind := m.data(e, rows, files...), replyPrivate
	if m.mode == moduleModeUpdate {
		kind = replyUpdate
		d.Attachments = &[]*discordgo.MessageAttachment{}
	}
	m.reply(kind, d)
}

func (m *identityPress) text(s string) {
	// Never over a message that isn't the presser's own, such as a staff card.
	m.reply(replyPrivate, &discordgo.InteractionResponseData{Content: s, AllowedMentions: &discordgo.MessageAllowedMentions{}})
}

func (m *identityPress) embed(title string, color int, text string) *discordgo.MessageEmbed {
	name := ""
	if m.c != nil {
		name = m.c.Name
	}
	return &discordgo.MessageEmbed{Author: presentation.BrandAuthor(identityBrand), Title: title, Color: color, Description: text, Footer: presentation.Footer(name, "Only you can see this")}
}

// idButton leads to another screen of the same private message.
func idButton(icon, label string, style discordgo.ButtonStyle, action string, args ...any) discordgo.Button {
	return iconButton(discordgo.Button{CustomID: identityID(moduleModeUpdate, action, args...), Label: label, Style: style}, icon)
}

func (m *identityPress) busy(what string, err error) {
	slog.Warn("component=identity", "event", "screen_failed", "what", what, "guild", m.i.GuildID, "err", err.Error())
	e := m.embed("⏳ One moment", presentation.Amber, "Champion couldn't "+what+" just now. Nothing was changed. Try again in a moment.")
	m.show(e, buttonRow(idButton("🔄", "Try again", discordgo.PrimaryButton, "ulink")))
}

func identityPlatform(p string) string {
	switch p {
	case linking.PlatformPlayStation:
		return "PlayStation"
	case linking.PlatformXbox:
		return "Xbox"
	}
	return ""
}

func nameWord(p string) string {
	if p == linking.PlatformXbox {
		return "Xbox Gamertag"
	}
	return "PSN Online ID"
}

// platforms are those of the community's connected servers.
func (m *identityPress) platforms() []string {
	var out []string
	for _, p := range []string{linking.PlatformPlayStation, linking.PlatformXbox} {
		for _, s := range m.c.Servers {
			if s.Platform == p {
				out = append(out, p)
				break
			}
		}
	}
	return out
}

func (m *identityPress) serversOn(platform string) []repository.IdentityServer {
	var out []repository.IdentityServer
	for _, s := range m.c.Servers {
		if platform == "" || s.Platform == platform {
			out = append(out, s)
		}
	}
	return out
}

func serverList(list []repository.IdentityServer) string {
	names := make([]string, 0, len(list))
	for _, s := range list {
		names = append(names, "**"+presentation.SafeName(identityServerName(s), 48)+"**")
	}
	switch len(names) {
	case 0:
		return "the server"
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
}

func identityServerName(s repository.IdentityServer) string {
	if n := strings.TrimSpace(s.Name); n != "" {
		return n
	}
	return "DayZ server"
}

func (m *identityPress) arg(n int) string {
	if n < len(m.args) {
		return m.args[n]
	}
	if m.i.Type == discordgo.InteractionMessageComponent && n == len(m.args) {
		if v := m.i.MessageComponentData().Values; len(v) > 0 {
			return v[0]
		}
	}
	return ""
}

func (m *identityPress) num(n int) int64 {
	v, _ := strconv.ParseInt(m.arg(n), 10, 64)
	return v
}

// platformArg is a platform named by a button, when the community plays on it.
func (m *identityPress) platformArg(n int) string {
	for _, p := range m.platforms() {
		if p == m.arg(n) {
			return p
		}
	}
	return ""
}

// --- live updates -------------------------------------------------------------------------------------------

// watch keeps this press's message in step with a running check.
func (m *identityPress) watch(challengeID int64) {
	s := &m.a.identity
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.live == nil {
		s.live = map[int64]identityLive{}
	}
	for id, l := range s.live {
		if now.After(l.until) {
			delete(s.live, id)
		}
	}
	s.live[challengeID] = identityLive{i: m.i, edit: m.edit, until: now.Add(14 * time.Minute)}
}

// identityMoved shows a member what their gestures did, and brings in staff when they must decide.
func (a *App) identityMoved(o linking.EmoteOutcome) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	s := &a.identity
	s.mu.Lock()
	l, ok := s.live[o.Challenge.ID]
	if o.Challenge.Status != linking.ChallengeOpen {
		delete(s.live, o.Challenge.ID)
	}
	s.mu.Unlock()
	asked := true
	if o.Review != nil {
		asked = a.postIdentityReview(ctx, o.Review)
		if !asked {
			_ = a.Identity.Cancel(ctx, o.Review.GuildID, o.Review.DiscordUserID)
		}
	}
	if ok && l.edit != nil && time.Now().Before(l.until) {
		if c, err := a.Identities.Community(ctx, l.i.GuildID); err == nil && c != nil {
			m := &identityPress{a: a, i: l.i, c: c, mode: moduleModeUpdate, edit: l.edit, reply: func(_ string, d *discordgo.InteractionResponseData) { l.edit(d) }}
			if !asked {
				m.noStaffChannel()
			} else {
				identityLinkScreen(ctx, m)
			}
		}
	}
	switch {
	case o.Linked:
		a.identityDM(o.Challenge.DiscordUserID, "✅ You're linked", fmt.Sprintf("**%s** on %s is now your verified CHAMPIONS® identity. Open **My Account** in the link channel to see your card.", presentation.SafeName(o.Challenge.Gamertag, 40), identityPlatform(o.Challenge.Platform)), presentation.NoticeSuccess)
	case (o.Challenge.Status == linking.ChallengeFailed || o.Challenge.Status == linking.ChallengeExpired) && !(ok && time.Now().Before(l.until)):
		// The message with the check can't change any more, and they may still be waiting.
		a.identityDM(o.Challenge.DiscordUserID, "The check didn't pass", fmt.Sprintf("Champion read the server's log, and the gestures for **%s** didn't match. Nothing was linked. Open **Link My Account** in the link channel to try again or ask staff.", presentation.SafeName(o.Challenge.Gamertag, 40)), presentation.NoticeInfo)
	case o.Review != nil && asked:
		a.identityDM(o.Challenge.DiscordUserID, "🛡️ Staff will finish this", "You proved the account is yours. It is linked to another Discord member, so this server's staff will confirm the move. You'll get a message here when they answer.", presentation.NoticeInfo)
	}
}

func (a *App) identityDM(userID, title, text string, tone presentation.NoticeTone) {
	if a.identityDMs != nil { // tests
		a.identityDMs(userID, title, text)
		return
	}
	if userID == "" || a.Discord == nil || a.Discord.Session() == nil {
		return
	}
	ch, err := a.Discord.Session().UserChannelCreate(userID)
	if err == nil {
		_, err = a.Discord.Session().ChannelMessageSendComplex(ch.ID, presentation.NoticeMessage(presentation.NoticeEmbed(title, text, tone, time.Now())))
	}
	if err != nil {
		slog.Info("component=identity", "event", "dm_not_delivered", "err", err.Error()) // DMs closed
	}
}

// --- the public panel --------------------------------------------------------------------------------------

// identityPanel is the link channel's panel for a community that uses the guided link.
func (a *App) identityPanel(guildRowID int64) (discord.PanelContent, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if a.Identity == nil || !a.identityOn(ctx, guildRowID) {
		return discord.PanelContent{}, false
	}
	return identityPanelContent(), true
}

func identityPanelContent() discord.PanelContent {
	e := &discordgo.MessageEmbed{Author: presentation.BrandAuthor(identityBrand), Title: "Your identity. Your legacy.", Color: presentation.Crimson,
		Description: "**Connect. Compete. Conquer.**\nLink your console account once and everything you do on the server counts as yours.",
		Fields: []*discordgo.MessageEmbedField{
			{Name: "What it opens", Value: "⚔️ Combat statistics\n🏆 Ranked and rewards\n🏦 Bank and daily reward", Inline: true},
			{Name: "\u200b", Value: "🛒 Trader and shop\n🛡️ Factions\n🧭 Your own Player Hub", Inline: true},
			{Name: "How it works", Value: "Choose your platform, enter your name, and make four gestures in the game to prove it's you. Champion never asks for a console password."},
		},
		Footer: presentation.Footer("", "Every answer is private")}
	c := discord.PanelContent{Embed: e, Components: buttonRow(
		iconButton(discordgo.Button{CustomID: identityID(moduleModePrivate, "link"), Label: "Link My Account", Style: discordgo.DangerButton}, "🔗"),
		iconButton(discordgo.Button{CustomID: identityID(moduleModePrivate, "me"), Label: "My Account", Style: discordgo.SecondaryButton}, "🪪"),
		iconButton(discordgo.Button{CustomID: identityID(moduleModePrivate, "help"), Label: "Need Help?", Style: discordgo.SecondaryButton}, "❔"))}
	if png, err := identitycard.Sign(); err == nil {
		e.Image = &discordgo.MessageEmbedImage{URL: "attachment://champions-identity.png"}
		c.Files = []discord.PanelFile{{Name: "champions-identity.png", ContentType: "image/png", Data: png}}
	} else {
		slog.Warn("component=identity", "event", "sign_failed", "err", err.Error())
	}
	return c
}

// --- staff -------------------------------------------------------------------------------------------------

// postIdentityReview puts a request before staff, in the staff alerts channel and nowhere else. It
// reports whether staff can see it.
func (a *App) postIdentityReview(ctx context.Context, r *linking.Review) bool {
	if a.ChannelRoutes == nil {
		return false
	}
	channel := ""
	for _, route := range []string{"ADMIN_ALERTS", "ADMIN_LOGS"} {
		id, _, err := a.ChannelRoutes.Resolve(ctx, r.GuildID, r.ServerID, route)
		if err == nil && id != "" && a.adminAlertsChannelAllowed(ctx, "identity", r.GuildID, r.ServerID, id) {
			channel = id
			break
		}
	}
	if channel == "" {
		slog.Warn("component=identity", "event", "review_no_staff_channel", "guild_id", r.GuildID, "server_id", r.ServerID)
		return false
	}
	embed, rows := identityReviewCard(r)
	msg := &discordgo.MessageSend{Embeds: []*discordgo.MessageEmbed{embed}, Components: rows, AllowedMentions: &discordgo.MessageAllowedMentions{}}
	send := a.identitySend
	if send == nil {
		if a.Discord == nil || a.Discord.Session() == nil {
			return false
		}
		send = func(channel string, msg *discordgo.MessageSend) error {
			_, err := a.feedSender(r.ServerID).ChannelMessageSendComplex(channel, msg)
			return err
		}
	}
	if err := send(channel, msg); err != nil {
		slog.Warn("component=identity", "event", "review_not_posted", "guild_id", r.GuildID, "err", err.Error())
		return false
	}
	return true
}

func identityReviewCard(r *linking.Review) (*discordgo.MessageEmbed, []discordgo.MessageComponent) {
	title, text := "🔗 A member asks to be linked", "They could not do the in-game check. Make sure this is really their account before you approve, for example by meeting them on the server."
	if r.Kind == linking.ReviewRecover {
		title, text = "🛡️ A member asks for an account that is linked to someone else", "They have **not** proven it in the game. Approving takes the account from the member it is linked to now, so be certain."
		if r.Proven {
			text = "They **proved in the game** that they control it. Approving moves the link to them; the player's stats, points and purchases stay with the player."
		}
	}
	e := &discordgo.MessageEmbed{Author: presentation.BrandAuthor(identityBrand), Title: title, Color: presentation.Amber, Description: text}
	embedField(e, "Asking", "<@"+r.DiscordUserID+">", true)
	embedField(e, identityPlatform(r.Platform), presentation.SafeName(r.Gamertag, 40), true)
	if r.HolderID != "" {
		embedField(e, "Linked to at the time", "<@"+r.HolderID+">", true)
	}
	embedField(e, "In-game proof", map[bool]string{true: "✅ Passed", false: "None"}[r.Proven], true)
	return e, buttonRow(
		discordgo.Button{CustomID: identityID(moduleModeUpdate, "yes", r.ID), Label: "Approve", Style: discordgo.SuccessButton},
		discordgo.Button{CustomID: identityID(moduleModeUpdate, "no", r.ID), Label: "Decline", Style: discordgo.DangerButton})
}

// identityDecide is Approve or Decline on a staff card.
func identityDecide(ctx context.Context, m *identityPress) {
	approve := strings.HasPrefix(m.i.MessageComponentData().CustomID, identityID(moduleModeUpdate, "yes"))
	r, err := m.a.Identities.Review(ctx, m.c.GuildRowID, m.num(0))
	if err != nil {
		m.text(discord.ReplyTryAgain)
		return
	}
	if r == nil || !discord.IsServerStaff(m.i, r.ServerID) {
		m.text(discord.ReplyNeedsPermission("answer link requests"))
		return
	}
	done, err := m.a.Identity.Decide(ctx, m.c.GuildRowID, r.ID, m.userID(), approve)
	switch {
	case errors.Is(err, linking.ErrOwnReview):
		m.text("Someone else on staff has to answer your own request.")
		return
	case errors.Is(err, linking.ErrPlayerClaimed):
		m.text("This account was linked to another member while the request waited. Decline it, and the member can ask again.")
		return
	case errors.Is(err, linking.ErrReviewClosed):
		e, _ := identityReviewCard(r)
		e.Title, e.Color, e.Description = "This request is closed", presentation.Neutral, "It was answered or withdrawn already."
		m.show(e, nil)
		return
	case err != nil:
		slog.Warn("component=identity", "event", "decide_failed", "err", err.Error())
		m.text(discord.ReplyTryAgain)
		return
	}
	e, _ := identityReviewCard(r)
	verdict := "Declined"
	e.Title, e.Color = "Link request declined", presentation.Neutral
	if approve {
		verdict, e.Title, e.Color = "Approved", "✅ Link request approved", presentation.Green
	}
	e.Description = fmt.Sprintf("%s by <@%s> <t:%d:R>.", verdict, m.userID(), time.Now().Unix())
	m.show(e, nil)
	name := presentation.SafeName(done.Gamertag, 40)
	go func() {
		if !approve {
			m.a.identityDM(done.DiscordUserID, "Your link request was declined", "This server's staff did not confirm that **"+name+"** is yours. You can still prove it yourself with the in-game check.", presentation.NoticeWarning)
			return
		}
		m.a.identityDM(done.DiscordUserID, "✅ You're linked", "Staff confirmed **"+name+"** as your CHAMPIONS® identity. Open **My Account** in the link channel to see your card.", presentation.NoticeSuccess)
		if done.HolderID != "" {
			m.a.identityDM(done.HolderID, "Your account link was moved", "This server's staff moved **"+name+"** to the member who showed that the account is theirs. If that is wrong, contact the staff.", presentation.NoticeWarning)
		}
	}()
}
