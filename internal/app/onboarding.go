package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/featureflags"
	"github.com/yourname/dayz-killfeed/internal/onboarding"
	"github.com/yourname/dayz-killfeed/internal/presentation"
)

// Member onboarding in Discord (docs/MEMBER_ONBOARDING.md). Champion adds one button to the owner's
// own welcome, rules and verification panels; behind them is one private message. A button is only a
// hint of what was pressed: who pressed comes from Discord, where they stand from the database.
//
// The member role follows from what is stored, never from a press. When the database or Discord does
// not answer, nothing is given and nothing is taken.

const (
	onboardingPrefix  = "champion:onb:"
	onboardingEvery   = 20 * time.Second
	onboardingBatch   = 10
	onboardingRecheck = time.Hour
	onboardingRetry   = 5 * time.Minute
	onboardingGone    = 6 * time.Hour // left the server; a rejoin is handled at once
)

// onboardingDiscord is what onboarding asks of Discord.
type onboardingDiscord interface {
	Member(guildID, userID string) (*discordgo.Member, error)
	Members(guildID, after string, limit int) ([]*discordgo.Member, error)
	Roles(guildID string) ([]*discordgo.Role, error)
	AddRole(guildID, userID, roleID string) error
	RemoveRole(guildID, userID, roleID string) error
	BotID() string
}

type onboardingSession struct {
	s   *discordgo.Session
	bot func() string
}

func (o onboardingSession) Member(g, u string) (*discordgo.Member, error) {
	return o.s.GuildMember(g, u)
}
func (o onboardingSession) Members(g, after string, limit int) ([]*discordgo.Member, error) {
	return o.s.GuildMembers(g, after, limit)
}
func (o onboardingSession) Roles(g string) ([]*discordgo.Role, error) { return o.s.GuildRoles(g) }
func (o onboardingSession) AddRole(g, u, r string) error              { return o.s.GuildMemberRoleAdd(g, u, r) }
func (o onboardingSession) RemoveRole(g, u, r string) error {
	return o.s.GuildMemberRoleRemove(g, u, r)
}
func (o onboardingSession) BotID() string { return o.bot() }

func (a *App) startOnboarding(ctx context.Context, session *discordgo.Session, routes *discord.InteractionRouter) {
	routes.ComponentPrefix(onboardingPrefix+moduleModePrivate+":", discord.AckPrivate, a.HandleOnboarding)
	routes.ComponentPrefix(onboardingPrefix+moduleModeUpdate+":", discord.AckUpdate, a.HandleOnboarding)
	if a.Onboarding == nil || session == nil {
		return
	}
	a.onboardingAPI = onboardingSession{s: session, bot: a.Discord.BotID}
	a.Discord.AddMemberJoinHandler(func(_ *discordgo.Session, m *discordgo.GuildMemberAdd) {
		if m != nil && m.Member != nil && m.User != nil && !m.User.Bot {
			go a.onboardingRejoined(ctx, m.GuildID, m.User.ID)
		}
	})
	go a.singleton(ctx, "member_onboarding", a.runOnboarding)
}

// onboardingOn is whether Champion looks after the member role of a community right now.
func (a *App) onboardingOn(ctx context.Context, s onboarding.Settings) bool {
	return s.Mode == onboarding.ModeOn && s.MemberRoleID != "" && a.guildFlagOn(ctx, s.GuildRowID, featureflags.MemberOnboarding)
}

// --- the member role --------------------------------------------------------------------------------------

func (a *App) runOnboarding(ctx context.Context) {
	ticker := time.NewTicker(onboardingEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.onboardingPass(ctx)
		}
	}
}

func (a *App) onboardingPass(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("component=onboarding", "event", "pass_panic", "err", fmt.Sprint(r))
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	list, err := a.Onboarding.Active(ctx)
	if err != nil {
		slog.Warn("component=onboarding", "event", "list_failed", "err", err.Error())
		return
	}
	for _, s := range list {
		if !a.onboardingOn(ctx, s) {
			continue
		}
		due, err := a.Onboarding.Due(ctx, s.GuildRowID, onboardingRecheck, onboardingBatch)
		if err != nil {
			slog.Warn("component=onboarding", "event", "due_failed", "guild_id", s.GuildRowID, "err", err.Error())
			continue
		}
		for _, user := range due {
			if ctx.Err() != nil {
				return
			}
			_, _ = a.onboardingApply(ctx, s, user) // logged there
		}
	}
}

// onboardingApply makes one member's role match where they stand, and reports whether they are in.
func (a *App) onboardingApply(ctx context.Context, s onboarding.Settings, userID string) (in bool, err error) {
	wait := onboardingRetry
	defer func() {
		if err != nil {
			slog.Warn("component=onboarding", "event", "role_failed", "guild_id", s.GuildRowID, "err", err.Error())
			_ = a.Onboarding.Later(ctx, s.GuildRowID, userID, err.Error(), wait)
		}
	}()
	if a.onboardingAPI == nil {
		return false, errors.New("discord is not connected")
	}
	// Discord first, the stored state last: a link that ends while Discord answers is not missed.
	m, err := a.onboardingAPI.Member(s.DiscordGuildID, userID)
	if err != nil {
		var rest *discordgo.RESTError
		if errors.As(err, &rest) && rest.Message != nil && rest.Message.Code == discordgo.ErrCodeUnknownMember {
			wait = onboardingGone
		}
		return false, fmt.Errorf("read member: %w", err)
	}
	state, err := a.Onboarding.Member(ctx, s.GuildRowID, userID)
	if err != nil {
		return false, err
	}
	switch state.Action(slices.Contains(m.Roles, s.MemberRoleID)) {
	case onboarding.Give:
		if why, err := a.onboardingRoleRefusal(s.DiscordGuildID, s.MemberRoleID); err != nil {
			return false, err
		} else if why != "" {
			return false, errors.New("member role refused: " + why)
		}
		if err := a.onboardingAPI.AddRole(s.DiscordGuildID, userID, s.MemberRoleID); err != nil {
			return false, fmt.Errorf("give member role: %w", err)
		}
		slog.Info("component=onboarding", "event", "member_role_given", "guild_id", s.GuildRowID)
		a.rankRoleMemberChanged(s.GuildRowID, userID)
	case onboarding.Take:
		if err := a.onboardingAPI.RemoveRole(s.DiscordGuildID, userID, s.MemberRoleID); err != nil {
			return false, fmt.Errorf("take member role: %w", err)
		}
		slog.Info("component=onboarding", "event", "member_role_taken", "guild_id", s.GuildRowID, "reason", "unlinked")
		a.rankRoleMemberChanged(s.GuildRowID, userID)
		return false, a.Onboarding.Checked(ctx, s.GuildRowID, userID, false)
	}
	if !state.Finished() {
		return false, nil
	}
	a.onboardingLinkedRole(s, m)
	return true, a.Onboarding.Checked(ctx, s.GuildRowID, userID, true)
}

// onboardingLinkedRole puts back the role of a linked account when somebody removed it or the member
// came back. The link service gives it once and does not look again.
func (a *App) onboardingLinkedRole(s onboarding.Settings, m *discordgo.Member) {
	if a.setupStore == nil || m.User == nil {
		return
	}
	setup, err := a.setupStore.Get(s.DiscordGuildID)
	if err != nil || setup == nil || setup.VerifiedRoleID == "" || slices.Contains(m.Roles, setup.VerifiedRoleID) {
		return
	}
	if err := a.onboardingAPI.AddRole(s.DiscordGuildID, m.User.ID, setup.VerifiedRoleID); err != nil {
		slog.Warn("component=onboarding", "event", "linked_role_failed", "guild_id", s.GuildRowID, "err", err.Error())
	}
}

func (a *App) onboardingRoleRefusal(discordGuildID, roleID string) (string, error) {
	roles, err := a.onboardingAPI.Roles(discordGuildID)
	if err != nil {
		return "", fmt.Errorf("read roles: %w", err)
	}
	bot, err := a.onboardingAPI.Member(discordGuildID, a.onboardingAPI.BotID())
	if err != nil {
		return "", fmt.Errorf("read Champion's roles: %w", err)
	}
	return onboarding.RoleRefusal(roles, bot.Roles, discordGuildID, roleID), nil
}

// onboardingRejoined gives a finished member who came back their role at once. Without the members
// intent there is no join event, and the regular pass finds them instead.
func (a *App) onboardingRejoined(ctx context.Context, discordGuildID, userID string) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, guildRowID, err := a.Guilds.GetGuild(ctx, discordGuildID)
	if err != nil || guildRowID == 0 {
		return
	}
	s, err := a.Onboarding.Settings(ctx, guildRowID)
	if err != nil || !a.onboardingOn(ctx, s) {
		return
	}
	if m, err := a.Onboarding.Member(ctx, guildRowID, userID); err == nil && m.Finished() {
		_, _ = a.onboardingApply(ctx, s, userID)
	}
}

// --- the panels and the private message -------------------------------------------------------------------

func onboardingButton(icon, label string, style discordgo.ButtonStyle, mode, action string) discordgo.Button {
	return iconButton(discordgo.Button{CustomID: onboardingPrefix + mode + ":" + action, Label: label, Style: style}, icon)
}

var onboardingPanelButtons = map[string]discordgo.Button{
	"welcome":      onboardingButton("🚀", "Start here", discordgo.SuccessButton, moduleModePrivate, "start"),
	"server_rules": onboardingButton("✅", "I have read and accept the rules", discordgo.SuccessButton, moduleModePrivate, "rules"),
	"verification": onboardingButton("🛡️", "Verify me", discordgo.SuccessButton, moduleModePrivate, "verify"),
}

// onboardingPanelButton is the button an information panel gets while onboarding is on.
func (a *App) onboardingPanelButton(ctx context.Context, guildRowID int64, key string) ([]discordgo.MessageComponent, error) {
	b, ok := onboardingPanelButtons[key]
	if !ok || a.Onboarding == nil {
		return nil, nil
	}
	s, err := a.Onboarding.Settings(ctx, guildRowID)
	if err != nil || !a.onboardingOn(ctx, s) {
		return nil, err
	}
	return buttonRow(b), nil
}

func (a *App) HandleOnboarding(s *discordgo.Session, i *discordgo.InteractionCreate) {
	a.answerOnboarding(i, identityReply(s, i))
}

func (a *App) answerOnboarding(i *discordgo.InteractionCreate, reply func(string, *discordgo.InteractionResponseData)) {
	if i == nil || i.GuildID == "" || i.Type != discordgo.InteractionMessageComponent || i.Member == nil || i.Member.User == nil || i.Member.User.Bot {
		return
	}
	mode, action, _ := strings.Cut(strings.TrimPrefix(i.MessageComponentData().CustomID, onboardingPrefix), ":")
	show := func(e *discordgo.MessageEmbed, rows []discordgo.MessageComponent) {
		kind, d := replyPrivate, &discordgo.InteractionResponseData{Embeds: []*discordgo.MessageEmbed{e}, Components: append([]discordgo.MessageComponent{}, rows...), AllowedMentions: &discordgo.MessageAllowedMentions{}}
		if mode == moduleModeUpdate {
			kind = replyUpdate
		}
		reply(kind, d)
	}
	busy := func(err error) {
		slog.Warn("component=onboarding", "event", "screen_failed", "action", action, "err", err.Error())
		show(onboardingEmbed("", "⏳ One moment", presentation.Amber, "Champion couldn't save that just now. What you already finished is safe. Try again in a moment."),
			buttonRow(onboardingButton("🔄", "Try again", discordgo.PrimaryButton, moduleModeUpdate, "start")))
	}
	ctx, cancel := context.WithTimeout(context.Background(), identityLimit)
	defer cancel()
	if a.Onboarding == nil || a.Identities == nil {
		busy(errors.New("not started"))
		return
	}
	c, err := a.Identities.Community(ctx, i.GuildID)
	if err != nil {
		busy(err)
		return
	}
	var s onboarding.Settings
	if c != nil {
		if s, err = a.Onboarding.Settings(ctx, c.GuildRowID); err != nil {
			busy(err)
			return
		}
	}
	if c == nil || !a.onboardingOn(ctx, s) {
		show(onboardingEmbed("", "Not in use", presentation.Neutral, "This step isn't in use here right now, so there is nothing you need to do."), nil)
		return
	}
	user, note, quiz := i.Member.User.ID, "", false
	switch name, arg, _ := strings.Cut(action, ":"); name {
	case "start":
	case "rules":
		err = a.Onboarding.AcceptRules(ctx, s.GuildRowID, user)
	case "verify":
		if i.Member.Pending {
			note = "Discord still shows you its own welcome question. Finish that first, then press **Verify me** again."
			break
		}
		err, quiz = a.Onboarding.Confirm(ctx, s.GuildRowID, user), true
	case "quiz":
		quiz = true
	case "answer":
		values := i.MessageComponentData().Values
		if _, ok := onboarding.Accept(arg, values); ok {
			err = a.Onboarding.Answer(ctx, s.GuildRowID, user, arg, values)
		}
		quiz = true
	default:
		show(onboardingEmbed(c.Name, "Button expired", presentation.Neutral, discord.ReplyButtonExpired), nil)
		return
	}
	if err != nil {
		busy(err)
		return
	}
	m, err := a.Onboarding.Member(ctx, s.GuildRowID, user)
	if err != nil {
		busy(err)
		return
	}
	if quiz && m.ConfirmedAt != nil && m.AnsweredAt == nil {
		show(onboardingEmbed(c.Name, "📋 Five quick questions", presentation.Crimson, fmt.Sprintf("Pick an answer in each menu. Your choice is saved at once. **%d of %d** answered.", len(m.Answers), len(onboarding.Questions))), onboardingMenus(m))
		return
	}
	if m.Finished() {
		if in, err := a.onboardingApply(ctx, s, user); err != nil || !in {
			show(onboardingEmbed(c.Name, "✅ All steps finished", presentation.Amber, "Your access is on its way. Champion keeps trying by itself, so you don't have to do anything. If the channels aren't open in 10 minutes, open a support ticket."),
				buttonRow(onboardingButton("🔄", "Check again", discordgo.SecondaryButton, moduleModeUpdate, "start")))
			return
		}
		show(onboardingEmbed(c.Name, "🎉 You're in", presentation.Crimson, "Every step is finished and the whole server is open to you. See you out there."), nil)
		return
	}
	panels, err := a.Onboarding.PanelChannels(ctx, s.GuildRowID)
	if err != nil {
		busy(err)
		return
	}
	var servers []int64
	for _, x := range c.Servers {
		servers = append(servers, x.ServerID)
	}
	link := ""
	if u := a.linkChannelURL(ctx, s.GuildRowID, i.GuildID, servers); u != nil {
		link = *u
	}
	e, rows := onboardingChecklist(c.Name, i.GuildID, m, panels, link, note)
	show(e, rows)
}

func onboardingEmbed(community, title string, color int, text string) *discordgo.MessageEmbed {
	return &discordgo.MessageEmbed{Author: presentation.BrandAuthor("Onboarding"), Title: title, Color: color, Description: text, Footer: presentation.Footer(community, "Only you can see this")}
}

// onboardingChecklist shows what is done and leads to what is next. The rules are accepted under the
// rules themselves; only a community without a rules panel gets that button here.
func onboardingChecklist(community, discordGuildID string, m onboarding.Member, panels map[string]string, linkURL, note string) (*discordgo.MessageEmbed, []discordgo.MessageComponent) {
	steps := []struct {
		done bool
		text string
	}{
		{m.RulesAt != nil, "Read and accept the rules"},
		{m.ConfirmedAt != nil, "Verify yourself on Discord"},
		{m.AnsweredAt != nil, "Answer five quick questions"},
		{m.Linked, "Link your PlayStation account"},
	}
	var lines []string
	done := 0
	for n, s := range steps {
		icon := "⬜"
		if s.done {
			icon = "✅"
			done++
		}
		lines = append(lines, fmt.Sprintf("%s **%d.** %s", icon, n+1, s.text))
	}
	open := func(label, channel string) discordgo.Button {
		return discordgo.Button{Style: discordgo.LinkButton, Label: label, URL: "https://discord.com/channels/" + discordGuildID + "/" + channel}
	}
	var b []discordgo.MessageComponent
	switch {
	case m.RulesAt == nil && panels["server_rules"] != "":
		b = append(b, open("Read the rules", panels["server_rules"]))
	case m.RulesAt == nil:
		b = append(b, onboardingButton("✅", "I have read and accept the rules", discordgo.SuccessButton, moduleModeUpdate, "rules"))
	case m.ConfirmedAt == nil:
		b = append(b, onboardingButton("🛡️", "Verify me", discordgo.SuccessButton, moduleModeUpdate, "verify"))
	case m.AnsweredAt == nil:
		b = append(b, onboardingButton("📋", "Answer the questions", discordgo.PrimaryButton, moduleModeUpdate, "quiz"))
	}
	if !m.Linked && linkURL != "" {
		b = append(b, discordgo.Button{Style: discordgo.LinkButton, Label: "Link my account", URL: linkURL})
	}
	b = append(b, onboardingButton("🔄", "What's left?", discordgo.SecondaryButton, moduleModeUpdate, "start"))
	text := strings.Join(lines, "\n") + "\n\nThe rest of the server opens by itself when all four are done."
	if !m.Linked {
		text += " To link, you need to have played on the server first."
	}
	if note != "" {
		text = "⚠️ " + note + "\n\n" + text
	}
	return onboardingEmbed(community, fmt.Sprintf("🚀 Getting you in: %d of %d", done, len(steps)), presentation.Crimson, text), buttonRow(b...)
}

func onboardingMenus(m onboarding.Member) []discordgo.MessageComponent {
	var rows []discordgo.MessageComponent
	one := 1
	for _, q := range onboarding.Questions {
		menu := discordgo.SelectMenu{MenuType: discordgo.StringSelectMenu, CustomID: onboardingPrefix + moduleModeUpdate + ":answer:" + q.Key, Placeholder: q.Text, MinValues: &one, MaxValues: 1}
		if q.Many {
			menu.MaxValues = len(q.Options)
		}
		for _, o := range q.Options {
			menu.Options = append(menu.Options, discordgo.SelectMenuOption{Label: o.Label, Value: o.Value, Default: slices.Contains(m.Answers[q.Key], o.Value)})
		}
		rows = append(rows, discordgo.ActionsRow{Components: []discordgo.MessageComponent{menu}})
	}
	return rows
}

// --- /setup onboarding ------------------------------------------------------------------------------------

func (a *App) setupOnboarding(ctx context.Context, discordGuildID, actorID, mode, roleID string) string {
	if a.Onboarding == nil || a.Guilds == nil || a.onboardingAPI == nil {
		return discord.ReplyTryAgain
	}
	_, guildRowID, err := a.Guilds.GetGuild(ctx, discordGuildID)
	if err != nil {
		return discord.ReplyTryAgain
	}
	if guildRowID == 0 {
		return discord.ReplyNotSetUp
	}
	if !a.guildFlagOn(ctx, guildRowID, featureflags.MemberOnboarding) {
		return "Member onboarding isn't available for this Discord server."
	}
	s, err := a.Onboarding.Settings(ctx, guildRowID)
	if err != nil {
		return discord.ReplyTryAgain
	}
	if mode != "" || roleID != "" {
		if mode != "" {
			s.Mode = mode
		}
		if roleID != "" {
			s.MemberRoleID = roleID
		}
		if s.Mode != onboarding.ModeOff && s.MemberRoleID == "" {
			return "Choose the member role too: `/setup onboarding mode:… member_role:…`. Nothing was changed."
		}
		if s.MemberRoleID != "" && s.Mode != onboarding.ModeOff {
			why, err := a.onboardingRoleRefusal(discordGuildID, s.MemberRoleID)
			if err != nil {
				return "Discord didn't answer, so nothing was changed. Try again in a moment."
			}
			if why != "" {
				return "Nothing was changed: " + why + "."
			}
		}
		if err := a.Onboarding.SaveSettings(ctx, s, actorID); err != nil {
			slog.Warn("component=onboarding", "event", "save_failed", "guild_id", guildRowID, "err", err.Error())
			return discord.ReplyTryAgain
		}
		slog.Info("component=onboarding", "event", "settings_changed", "guild_id", guildRowID, "mode", s.Mode, "by", actorID)
		if a.infoBoards != nil {
			go a.infoBoards.syncAll(context.WithoutCancel(ctx)) // the panels gain or lose their button
		}
	}
	if s.Mode == onboarding.ModeOff {
		return "Member onboarding is **off**. Champion gives and removes no member role, and nobody lost one."
	}
	return a.onboardingReport(ctx, s)
}

const onboardingReportMembers = 5000

// onboardingReport compares everyone in the Discord server with what onboarding knows. It changes nothing.
func (a *App) onboardingReport(ctx context.Context, s onboarding.Settings) string {
	head := "Member onboarding is in **watch only**: nothing is given or removed."
	if s.Mode == onboarding.ModeOn {
		head = "Member onboarding is **on**."
	}
	head += " Member role: <@&" + s.MemberRoleID + ">.\n"
	states, err := a.Onboarding.Members(ctx, s.GuildRowID)
	if err != nil {
		return head + "The member list couldn't be read just now."
	}
	var give, take, unfinished, waiting []string
	in, seen, after := 0, 0, ""
	for seen < onboardingReportMembers {
		page, err := a.onboardingAPI.Members(s.DiscordGuildID, after, 1000)
		if err != nil {
			slog.Warn("component=onboarding", "event", "report_failed", "guild_id", s.GuildRowID, "err", err.Error())
			return head + "Discord didn't give Champion the member list. It needs the Server Members intent in the bot's Discord settings."
		}
		for _, m := range page {
			if m == nil || m.User == nil {
				continue
			}
			after = m.User.ID
			seen++
			if m.User.Bot {
				continue
			}
			state, has, name := states[m.User.ID], slices.Contains(m.Roles, s.MemberRoleID), "<@"+m.User.ID+">"
			switch act := state.Action(has); {
			case act == onboarding.Give:
				give = append(give, name)
			case act == onboarding.Take:
				take = append(take, name)
			case has && !state.Finished():
				unfinished = append(unfinished, name)
			case has:
				in++
			default:
				waiting = append(waiting, name)
			}
		}
		if len(page) < 1000 {
			break
		}
	}
	line := func(label string, who []string) string {
		if len(who) == 0 {
			return fmt.Sprintf("\n**%s:** 0", label)
		}
		text := strings.Join(who[:min(len(who), 12)], ", ")
		if len(who) > 12 {
			text += fmt.Sprintf(" and %d more", len(who)-12)
		}
		return fmt.Sprintf("\n**%s:** %d · %s", label, len(who), text)
	}
	return head + fmt.Sprintf("\n**Finished and in:** %d", in) +
		line("Finished, gets the role", give) + line("Unlinked, loses the role", take) +
		line("Has the role but isn't finished (keeps it)", unfinished) + line("No role, not finished", waiting)
}
