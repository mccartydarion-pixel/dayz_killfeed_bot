package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/jackc/pgx/v5"

	"github.com/yourname/dayz-killfeed/internal/channelmodules"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/presentation"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Buttons, menus and forms of the official channels (docs/CHANNEL_MODULES.md). They all arrive
// here through three prefixes, so they keep working after a restart: nothing about a press is kept
// in memory. An ID reads
//
//	champion:mod:<mode>:<action>:<serverID>[:argument…]
//
// and is only a hint of what was pressed. Before an action runs, moduleGate looks up the press's
// own Discord server, checks that the named DayZ server belongs to it, that the channel type is
// switched on there and that the plan includes it, and resolves who pressed from Discord's own
// member data. The action then checks its own permission (a faction's leader, staff, the player
// themself) where it changes something.

const (
	modulePrefix = "champion:mod:"
	// The mode says how Discord must be answered. "o" opens a form (Discord takes nothing else
	// first), "p" answers privately, "u" replaces the private message the button is on.
	moduleModeOpen    = "o"
	moduleModePrivate = "p"
	moduleModeUpdate  = "u"
	moduleActionLimit = 12 * time.Second
	// moduleConfirmFor is how long a confirmation button stays valid.
	moduleConfirmFor = 15 * time.Minute
)

func moduleID(mode, action string, serverID int64, args ...any) string {
	id := fmt.Sprintf("%s%s:%s:%d", modulePrefix, mode, action, serverID)
	for _, a := range args {
		id += ":" + fmt.Sprint(a)
	}
	return id
}

// moduleAction is what one action needs.
type moduleAction struct {
	mode  string
	typ   string // the channel type it belongs to; "" = any live official channel of the server
	staff bool
	run   func(ctx context.Context, m *modulePress)
}

// modulePress is one press that passed the gate.
type modulePress struct {
	a     *App
	i     *discordgo.InteractionCreate
	mode  string
	scope moduleScope
	// targets are all the official channels of the Discord server, as the gate read them.
	targets []repository.ModuleTarget
	args    []string
	user    *repository.AppUser
	reply   func(kind string, data *discordgo.InteractionResponseData)
	// later puts a picture into the answer after it was sent (nil: the answer stays as it is).
	later func(embeds []*discordgo.MessageEmbed, file *discordgo.File)
}

const (
	replyPrivate = "private"
	replyUpdate  = "update"
	replyModal   = "modal"
)

func (m *modulePress) say(text string) { m.show(text, nil, nil) }

// show answers with text, an embed and components: a new private message, or in update mode the
// same private message replaced (its old buttons go away).
func (m *modulePress) show(text string, e *discordgo.MessageEmbed, rows []discordgo.MessageComponent) {
	m.send(text, e, rows)
}

// send is show with pictures. Replacing a message drops the pictures it had.
func (m *modulePress) send(text string, e *discordgo.MessageEmbed, rows []discordgo.MessageComponent, files ...*discordgo.File) {
	data := &discordgo.InteractionResponseData{Files: files, Content: text, Embeds: []*discordgo.MessageEmbed{}, Components: []discordgo.MessageComponent{}, AllowedMentions: &discordgo.MessageAllowedMentions{}}
	if e != nil {
		data.Embeds = append(data.Embeds, e)
	}
	data.Components = append(data.Components, rows...)
	kind := replyPrivate
	if m.mode == moduleModeUpdate {
		kind = replyUpdate
		data.Attachments = &[]*discordgo.MessageAttachment{}
	}
	m.reply(kind, data)
}

type formField struct {
	id, label, hint string
	max             int
	long, required  bool
	value           string
}

// form opens a form whose submission runs action and is answered by a new private message.
func (m *modulePress) form(title, action string, fields ...formField) {
	m.formAs(moduleModePrivate, title, action, nil, fields...)
}

// formAs is form with the way the submission is answered (moduleModeUpdate replaces the private
// message the form was opened from) and arguments for the action.
func (m *modulePress) formAs(mode, title, action string, args []any, fields ...formField) {
	rows := make([]discordgo.MessageComponent, 0, len(fields))
	for _, f := range fields {
		style := discordgo.TextInputShort
		if f.long {
			style = discordgo.TextInputParagraph
		}
		rows = append(rows, discordgo.ActionsRow{Components: []discordgo.MessageComponent{discordgo.TextInput{CustomID: f.id, Label: f.label, Placeholder: f.hint, Style: style, MaxLength: f.max, Required: f.required, Value: f.value}}})
	}
	m.reply(replyModal, &discordgo.InteractionResponseData{CustomID: moduleID(mode, action, m.scope.ServerID, args...), Title: title, Components: rows})
}

// field is a submitted form value, trimmed.
func (m *modulePress) field(id string) string {
	if m.i.Type != discordgo.InteractionModalSubmit {
		return ""
	}
	for _, row := range m.i.ModalSubmitData().Components {
		if ar, ok := row.(*discordgo.ActionsRow); ok {
			for _, c := range ar.Components {
				if ti, ok := c.(*discordgo.TextInput); ok && ti.CustomID == id {
					return strings.TrimSpace(ti.Value)
				}
			}
		}
	}
	return ""
}

// picked is the values chosen in a menu.
func (m *modulePress) picked() []string {
	if m.i.Type != discordgo.InteractionMessageComponent {
		return nil
	}
	return m.i.MessageComponentData().Values
}

// arg is a number carried by the ID, or chosen in the menu when the ID has none.
func (m *modulePress) arg(n int) int64 {
	raw := ""
	if n < len(m.args) {
		raw = m.args[n]
	} else if v := m.picked(); n == len(m.args) && len(v) > 0 {
		raw = v[0]
	}
	v, _ := strconv.ParseInt(raw, 10, 64)
	return v
}

func (m *modulePress) failed(what string, err error) {
	slog.Warn("component=channel_modules", "event", "action_failed", "action", what, "installation_id", m.scope.InstallationID, "err", err.Error())
	m.say(discord.ReplyCouldNot(what))
}

// sameButton is the pressed button again, for an answer that replaces the message it was on. A
// confirmation that failed before it did anything stays the same request that way.
func (m *modulePress) sameButton() []discordgo.MessageComponent {
	if m.mode != moduleModeUpdate || m.i.Type != discordgo.InteractionMessageComponent || len(m.picked()) > 0 {
		return nil
	}
	return buttonRow(discordgo.Button{CustomID: m.i.MessageComponentData().CustomID, Label: "Try again", Style: discordgo.PrimaryButton})
}

func (m *modulePress) discordID() string { return m.user.DiscordUserID }

func (m *modulePress) staff() bool { return discord.IsServerStaff(m.i, m.scope.ServerID) }

// player is the presser's verified DayZ player. When there is none it answers with how to link
// and returns 0.
func (m *modulePress) player(ctx context.Context) int64 {
	id, err := m.a.Links.GetVerifiedPlayerByDiscord(ctx, m.scope.GuildRowID, m.discordID())
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		slog.Warn("component=channel_modules", "event", "action_failed", "action", "look up your gamertag", "installation_id", m.scope.InstallationID, "err", err.Error())
		m.show(discord.ReplyCouldNot("look up your gamertag"), nil, m.sameButton())
		return 0
	}
	if err != nil || id == 0 {
		m.show("Link your gamertag first, so Champion knows which player you are.", nil, buttonRow(discordgo.Button{CustomID: "champion:link:open:v1", Label: "Link my gamertag", Style: discordgo.PrimaryButton}))
		return 0
	}
	return id
}

func buttonRow(b ...discordgo.MessageComponent) []discordgo.MessageComponent {
	if len(b) == 0 {
		return nil
	}
	return []discordgo.MessageComponent{discordgo.ActionsRow{Components: b}}
}

func menuRow(id, placeholder string, options []discordgo.SelectMenuOption) []discordgo.MessageComponent {
	if len(options) == 0 {
		return nil
	}
	if len(options) > 25 {
		options = options[:25]
	}
	return buttonRow(discordgo.SelectMenu{CustomID: id, Placeholder: placeholder, Options: options})
}

func modButton(mode, action string, serverID int64, label string, style discordgo.ButtonStyle, args ...any) discordgo.Button {
	return discordgo.Button{CustomID: moduleID(mode, action, serverID, args...), Label: label, Style: style}
}

// registerModuleRoutes connects the prefixes. Registered whether or not any module is on: a press
// on a panel that was switched off a moment ago gets an answer, not "interaction failed".
func (a *App) registerModuleRoutes(routes *discord.InteractionRouter) {
	routes.ComponentPrefix(modulePrefix+moduleModeOpen+":", discord.AckSelf, a.HandleModuleInteraction)
	routes.ComponentPrefix(modulePrefix+moduleModePrivate+":", discord.AckPrivate, a.HandleModuleInteraction)
	routes.ComponentPrefix(modulePrefix+moduleModeUpdate+":", discord.AckUpdate, a.HandleModuleInteraction)
	routes.ModalPrefix(modulePrefix, discord.AckPrivate, a.HandleModuleInteraction)
	routes.ModalPrefix(modulePrefix+moduleModeUpdate+":", discord.AckUpdate, a.HandleModuleInteraction)
}

// HandleModuleInteraction answers one press on an official channel's panel.
func (a *App) HandleModuleInteraction(s *discordgo.Session, i *discordgo.InteractionCreate) {
	later := func(embeds []*discordgo.MessageEmbed, file *discordgo.File) { discord.AddPicture(s, i, embeds, file) }
	a.runModulePress(i, later, func(kind string, data *discordgo.InteractionResponseData) {
		switch kind {
		case replyModal:
			_ = discord.RespondModal(s, i, data)
		case replyUpdate:
			discord.RespondUpdate(s, i, data)
		default:
			discord.RespondPrivate(s, i, data)
		}
	})
}

func (a *App) runModulePress(i *discordgo.InteractionCreate, later func([]*discordgo.MessageEmbed, *discordgo.File), reply func(kind string, data *discordgo.InteractionResponseData)) {
	if i == nil || i.GuildID == "" || i.Member == nil || i.Member.User == nil || i.Member.User.Bot {
		return
	}
	var id string
	switch i.Type {
	case discordgo.InteractionMessageComponent:
		id = i.MessageComponentData().CustomID
	case discordgo.InteractionModalSubmit:
		id = i.ModalSubmitData().CustomID
	default:
		return
	}
	parts := strings.Split(strings.TrimPrefix(id, modulePrefix), ":")
	m := &modulePress{a: a, i: i, reply: reply, later: later}
	if len(parts) < 3 || a.ChannelModules == nil || a.SaaSUsers == nil || a.FactionHub == nil || a.Links == nil || a.EconomyChannels == nil {
		m.say(discord.ReplyButtonExpired)
		return
	}
	m.mode, m.args = parts[0], parts[3:]
	act, ok := moduleActions[parts[1]]
	serverID, err := strconv.ParseInt(parts[2], 10, 64)
	if !ok || err != nil || serverID <= 0 || act.mode != m.mode {
		m.say(discord.ReplyButtonExpired)
		return
	}
	limit := moduleActionLimit
	if m.mode == moduleModeOpen {
		limit = modalLookupBudget // a form cannot be deferred, so what comes before it must be quick
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	if refusal := a.moduleGate(ctx, m, act, serverID); refusal != "" {
		var again []discordgo.MessageComponent
		if refusal == discord.ReplyTryAgain {
			again = m.sameButton()
		}
		m.show(refusal, nil, again)
		return
	}
	act.run(ctx, m)
}

// moduleGate resolves the press and returns why it may not go on, or "".
func (a *App) moduleGate(ctx context.Context, m *modulePress, act moduleAction, serverID int64) string {
	targets, err := a.ChannelModules.GuildTargets(ctx, m.i.GuildID)
	if err != nil {
		return discord.ReplyTryAgain
	}
	m.targets = targets
	found := false
	for _, t := range targets {
		if t.ServerID == serverID && t.Live() && (act.typ == "" || t.Type.Key == act.typ) {
			m.scope.ModuleTarget, found = t, true
			break
		}
	}
	if !found && act.typ == channelmodules.Bank {
		return "The bank isn't open on this server right now. Your points are safe and stay yours."
	}
	if !found {
		return "This isn't switched on for this server right now."
	}
	if name := a.serverNameFunc(); name != nil {
		m.scope.ServerName = name(serverID)
	}
	if act.staff && !discord.IsServerStaff(m.i, serverID) {
		return discord.ReplyNeedsPermission("do this")
	}
	u := m.i.Member.User
	m.user, err = a.SaaSUsers.EnsureDiscordUser(ctx, u.ID, u.Username, u.GlobalName, u.Avatar)
	if err != nil {
		return discord.ReplyTryAgain
	}
	if m.user.BannedAt != nil {
		return "Your Champion account is suspended."
	}
	return ""
}

// moduleActions lists every action; moduleActionsInit fills it so the handlers can refer to it.
var moduleActions = map[string]moduleAction{}

func init() {
	for _, set := range []map[string]moduleAction{factionActions(), recruitmentActions(), economyActions(), bankActions()} {
		for name, act := range set {
			if _, dup := moduleActions[name]; dup {
				panic("duplicate module action " + name)
			}
			moduleActions[name] = act
		}
	}
}

// modulePanelBuilders returns the panel builder of every official channel type.
func (a *App) modulePanelBuilders() map[string]modulePanelBuilder {
	return map[string]modulePanelBuilder{
		channelmodules.FactionRegistration: a.registrationPanel,
		channelmodules.FactionRosters:      a.rostersPanel,
		channelmodules.ReigningFaction:     a.reigningPanel,
		channelmodules.FactionRankings:     a.rankingsPanel,
		channelmodules.WarDeclarations:     a.warsPanel,
		channelmodules.TerritoryControl:    a.territoryPanel,
		channelmodules.RaidReports:         a.raidsPanel,
		channelmodules.FactionHistory:      a.historyPanel,
		channelmodules.FactionRecruitment:  a.recruitmentPanel,
		channelmodules.LookingForFaction:   a.lffPanel,
		channelmodules.FreeAgents:          a.freeAgentsPanel,
		channelmodules.EconomyGuide:        a.economyGuidePanel,
		channelmodules.Bank:                a.bankPanel,
		channelmodules.DailyRewards:        a.dailyPanel,
		channelmodules.MoneyTransfers:      a.transfersPanel,
		channelmodules.Bounties:            a.bountiesPanel,
		channelmodules.RichList:            a.richListPanel,
		channelmodules.EconomyCommands:     a.economyCommandsPanel,
	}
}

// moduleEmbed starts a panel: the brand line, a title and the server it is about. No timestamp:
// a panel is only edited when something it shows changed.
func moduleEmbed(sc moduleScope, title string, color int) *discordgo.MessageEmbed {
	return &discordgo.MessageEmbed{Author: presentation.BrandAuthor(channelmodules.CategoryOf(sc.Type.Module).Label), Title: title, Color: color,
		Footer: presentation.Footer(moduleServerLabel(sc), presentation.FooterAutoRefresh)}
}

// moduleServerLabel names the DayZ server, except on a panel the whole Discord server shares.
func moduleServerLabel(sc moduleScope) string {
	if sc.Type.Scope == channelmodules.PerGuild {
		return ""
	}
	return sc.ServerName
}

// answerEmbed is a private answer's embed.
func (m *modulePress) answerEmbed(title string, color int) *discordgo.MessageEmbed {
	e := moduleEmbed(m.scope, title, color)
	e.Footer = presentation.Footer(moduleServerLabel(m.scope), "Only you can see this")
	return e
}

func embedField(e *discordgo.MessageEmbed, name, value string, inline bool) {
	if strings.TrimSpace(value) != "" && len(e.Fields) < presentation.LimitFields {
		e.Fields = append(e.Fields, &discordgo.MessageEmbedField{Name: name, Value: presentation.Truncate(value, presentation.LimitFieldValue), Inline: inline})
	}
}

// joinLines joins whole lines up to max characters and says how many were left out.
func joinLines(lines []string, max int) string {
	var b strings.Builder
	for n, l := range lines {
		if b.Len()+len(l) > max-40 {
			fmt.Fprintf(&b, "\n_and %s more_", presentation.FormatThousands(int64(len(lines)-n)))
			break
		}
		if n > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(l)
	}
	return b.String()
}

var typedAmount = regexp.MustCompile(`^(\d{1,18}|\d{1,3}([, ]\d{3}){1,5})$`)

// parsePoints reads a typed amount: digits, with optional thousands separators.
func parsePoints(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if !typedAmount.MatchString(raw) { // "10.5" and "10,5" are not amounts: never guess a zero
		return 0, errors.New("not a positive whole number")
	}
	v, err := strconv.ParseInt(strings.NewReplacer(",", "", " ", "").Replace(raw), 10, 64)
	if err != nil || v <= 0 {
		return 0, errors.New("not a positive whole number")
	}
	return v, nil
}

// confirmFresh reports whether a confirmation key (the Discord id of the form it came from) is
// recent.
func confirmFresh(key string) bool {
	at, err := discordgo.SnowflakeTimestamp(key)
	age := time.Since(at)
	return err == nil && age > -time.Minute && age < moduleConfirmFor
}

// findPlayer resolves a typed gamertag to one player of the guild, or answers why it cannot.
func (m *modulePress) findPlayer(ctx context.Context, name string) (repository.NamedPlayer, bool) {
	name = strings.TrimSpace(strings.TrimPrefix(name, "@"))
	found, err := m.a.Upgrades.FindPlayersByName(ctx, m.scope.GuildRowID, name)
	switch {
	case err != nil:
		m.failed("look up that player", err)
	case name == "" || len(found) == 0:
		m.say(discord.ReplyPlayerNotFound)
	case len(found) > 1:
		m.say("More than one player has that name, so Champion can't tell who you mean. Ask staff for help.")
	default:
		return found[0], true
	}
	return repository.NamedPlayer{}, false
}
