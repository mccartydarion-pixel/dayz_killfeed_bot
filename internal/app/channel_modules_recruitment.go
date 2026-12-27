package app

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/bwmarrin/discordgo"
	"github.com/jackc/pgx/v5"

	"github.com/yourname/dayz-killfeed/internal/channelmodules"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/factionhub"
	"github.com/yourname/dayz-killfeed/internal/presentation"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The three recruitment channels. Joining and applying use the Faction Hub's own Join and Apply
// buttons; what is added here is the directory, players' own posts and invitations.

func recruitmentActions() map[string]moduleAction {
	const rec, lff, free = channelmodules.FactionRecruitment, channelmodules.LookingForFaction, channelmodules.FreeAgents
	o, p, u := moduleModeOpen, moduleModePrivate, moduleModeUpdate
	return map[string]moduleAction{
		"recmine": {mode: p, typ: rec, run: showMyApplications},
		"recdrop": {mode: u, typ: rec, run: withdrawApplication},
		"recnext": {mode: p, typ: rec, run: reviewApplications},
		"recok":   {mode: u, typ: rec, run: decideApplication(true)},
		"recno":   {mode: u, typ: rec, run: decideApplication(false)},
		"inv":     {mode: p, run: func(ctx context.Context, m *modulePress) { m.showInvites(ctx, false) }},
		"invok":   {mode: u, run: answerInvite(true)},
		"invno":   {mode: u, run: answerInvite(false)},
		"lff":     {mode: o, typ: lff, run: openSeeker(repository.SeekerLFF)},
		"lffsave": {mode: p, typ: lff, run: saveSeeker(repository.SeekerLFF)},
		"lffoff":  {mode: p, typ: lff, run: removeSeeker(repository.SeekerLFF)},
		"lffsee":  {mode: p, typ: lff, run: showSeeker(repository.SeekerLFF)},
		"fa":      {mode: o, typ: free, run: openSeeker(repository.SeekerFreeAgent)},
		"fasave":  {mode: p, typ: free, run: saveSeeker(repository.SeekerFreeAgent)},
		"faoff":   {mode: p, typ: free, run: removeSeeker(repository.SeekerFreeAgent)},
		"fasee":   {mode: p, typ: free, run: showSeeker(repository.SeekerFreeAgent)},
		"seekinv": {mode: u, run: inviteSeeker},
	}
}

func (a *App) recruitmentPanel(ctx context.Context, sc moduleScope) (discord.PanelContent, error) {
	list, err := a.allFactions(ctx, sc, true)
	if err != nil {
		return discord.PanelContent{}, err
	}
	e := moduleEmbed(sc, "🛡️ Factions looking for members", presentation.Crimson)
	if len(list) == 0 {
		e.Description = "No faction is recruiting right now. Leaders open recruiting in their faction's settings."
	} else {
		var lines []string
		for _, f := range list {
			how := "join at once"
			if f.RecruitmentStatus == factionhub.RecruitmentInviteOnly {
				how = "apply first"
			}
			line := fmt.Sprintf("%s • %s • %s", factionTitle(f.Tag, f.Name), presentation.Plural(int64(f.MemberCount), "member", "members"), how)
			if about := strings.TrimSpace(f.Description); about != "" {
				line += "\n" + presentation.SafeName(about, 120)
			}
			if req := requirementsLine(f.Settings); req != "" {
				line += "\nWants: " + presentation.SafeName(req, 120)
			}
			lines = append(lines, line)
		}
		e.Description = joinLines(lines, 3800)
	}
	rows := menuRow(moduleID(moduleModePrivate, "profile", sc.ServerID), "Open a faction to join or apply", factionOptions(list))
	rows = append(rows, buttonRow(
		modButton(moduleModePrivate, "recmine", sc.ServerID, "My applications", discordgo.SecondaryButton),
		modButton(moduleModePrivate, "inv", sc.ServerID, "My invitations", discordgo.SecondaryButton),
		modButton(moduleModePrivate, "recnext", sc.ServerID, "Review applications", discordgo.SecondaryButton))...)
	return discord.PanelContent{Embed: e, Components: rows}, nil
}

func showMyApplications(ctx context.Context, m *modulePress) {
	my, ok := m.myFaction(ctx)
	if !ok {
		return
	}
	if len(my.Pending) == 0 {
		m.say("You have no application waiting.")
		return
	}
	var lines []string
	var rows []discordgo.MessageComponent
	for _, q := range my.Pending {
		lines = append(lines, fmt.Sprintf("• %s, sent %s", factionTitle(q.FactionTag, q.FactionName), presentation.Timestamp(q.CreatedAt, 'R')))
		if len(rows) < 5 {
			rows = append(rows, buttonRow(modButton(moduleModeUpdate, "recdrop", m.scope.ServerID, "Withdraw from ["+presentation.CleanName(q.FactionTag, 8)+"]", discordgo.SecondaryButton, q.FactionID, q.ID))...)
		}
	}
	m.show("**Your applications**\n"+joinLines(lines, 1800), nil, rows)
}

func withdrawApplication(ctx context.Context, m *modulePress) {
	if _, err := m.a.FactionHub.WithdrawApplication(ctx, m.scope.OrganizationID, m.scope.InstallationID, m.arg(0), m.arg(1), m.user.ID); err != nil {
		m.factionFailed("withdraw the application", err)
		return
	}
	m.say("Your application is withdrawn.")
}

// reviewApplications shows the oldest waiting application to the presser's own faction. The Hub
// checks that they are its leader or an officer.
func reviewApplications(ctx context.Context, m *modulePress) {
	my, ok := m.myFaction(ctx)
	if !ok {
		return
	}
	if my.Faction == nil || !factionhub.CanManageApplications(my.Member.RoleKey) {
		m.say("Only a faction's leader or officers can review its applications.")
		return
	}
	list, _, err := m.a.FactionHub.ListApplications(ctx, m.scope.OrganizationID, m.scope.InstallationID, my.Faction.ID, repository.HubAccess{UserID: m.user.ID}, factionhub.ApplicationPending, 1, 0)
	if err != nil {
		m.factionFailed("load the applications", err)
		return
	}
	if len(list) == 0 {
		m.say("No application is waiting.")
		return
	}
	q := list[0]
	e := m.answerEmbed("🛡️ Application to "+presentation.SafeName("["+my.Faction.Tag+"]", 12), presentation.Amber)
	e.Description = userName(q.User) + " (<@" + q.User.DiscordUserID + ">)"
	embedField(e, "Message", presentation.EscapeMarkdown(q.Message), false)
	embedField(e, "Sent", presentation.Timestamp(q.CreatedAt, 'R'), true)
	m.show("", e, buttonRow(
		modButton(moduleModeUpdate, "recok", m.scope.ServerID, "Accept", discordgo.SuccessButton, q.FactionID, q.ID),
		modButton(moduleModeUpdate, "recno", m.scope.ServerID, "Decline", discordgo.DangerButton, q.FactionID, q.ID)))
}

func decideApplication(accept bool) func(context.Context, *modulePress) {
	return func(ctx context.Context, m *modulePress) {
		factionID, appID := m.arg(0), m.arg(1)
		var err error
		text := "The application is declined."
		if accept {
			text = "Accepted. They're in your faction now."
			_, _, err = m.a.FactionHub.AcceptApplication(ctx, m.scope.OrganizationID, m.scope.InstallationID, factionID, appID, m.user.ID)
		} else {
			_, err = m.a.FactionHub.DenyApplication(ctx, m.scope.OrganizationID, m.scope.InstallationID, factionID, appID, m.user.ID)
		}
		if err != nil {
			m.factionFailed("answer the application", err)
			return
		}
		if accept {
			m.a.factionChanged(m.scope, factionID)
		}
		m.show(text, nil, buttonRow(modButton(moduleModePrivate, "recnext", m.scope.ServerID, "Next application", discordgo.SecondaryButton)))
	}
}

// --- invitations --------------------------------------------------------------------------------

// showInvites answers with the presser's waiting invitations. With quiet it answers only when
// there are any, and reports whether it did.
func (m *modulePress) showInvites(ctx context.Context, quiet bool) bool {
	list, err := m.a.FactionHub.Invites(ctx, m.scope.InstallationID, m.user.ID, 5)
	if err != nil {
		m.failed("load your invitations", err)
		return true
	}
	if len(list) == 0 {
		if !quiet {
			m.say("No faction has invited you.")
		}
		return false
	}
	var lines []string
	var rows []discordgo.MessageComponent
	for _, v := range list {
		line := "• " + safeLabel(v.Faction)
		if v.InvitedBy != "" {
			line += " by " + presentation.SafeName(v.InvitedBy, 32)
		}
		lines = append(lines, line+", "+presentation.Timestamp(v.CreatedAt, 'R'))
		short := presentation.CleanName(v.Faction, 40)
		rows = append(rows, buttonRow(
			modButton(moduleModeUpdate, "invok", m.scope.ServerID, "Join "+short, discordgo.SuccessButton, v.ID),
			modButton(moduleModeUpdate, "invno", m.scope.ServerID, "Decline "+short, discordgo.SecondaryButton, v.ID))...)
	}
	m.show("**Your invitations**\n"+strings.Join(lines, "\n"), nil, rows)
	return true
}

func answerInvite(accept bool) func(context.Context, *modulePress) {
	return func(ctx context.Context, m *modulePress) {
		f, err := m.a.FactionHub.AnswerInvite(ctx, m.scope.OrganizationID, m.scope.InstallationID, m.arg(0), m.user.ID, accept)
		if errors.Is(err, factionhub.ErrAlreadyInFaction) {
			m.say("You're already in a faction on this server. Leave it before you join another.")
			return
		}
		if err != nil {
			m.factionFailed("answer the invitation", err)
			return
		}
		if !accept {
			m.say("You declined " + factionTitle(f.Tag, f.Name) + ".")
			return
		}
		m.a.factionChanged(m.scope, f.ID)
		m.say("Welcome to " + factionTitle(f.Tag, f.Name) + ".")
	}
}

// --- posts of players without a faction -----------------------------------------------------------

func seekerType(kind string) string {
	if kind == repository.SeekerFreeAgent {
		return channelmodules.FreeAgents
	}
	return channelmodules.LookingForFaction
}

const seekerPanelMax = 15

func platformName(key string) string {
	switch strings.ToUpper(key) {
	case "PS", "PS4", "PS5", "PLAYSTATION", "PSN":
		return "PlayStation"
	case "XB", "XBOX", "XBOXONE", "XBL":
		return "Xbox"
	case "PC", "STEAM":
		return "PC"
	}
	return ""
}

// seekerSummary is the first line about a player: name, gamertag, platform.
func seekerSummary(s repository.Seeker) string {
	out := "**" + userName(s.User) + "**"
	if s.Gamertag != "" {
		out += " • " + presentation.SafeName(s.Gamertag, 32)
	}
	if p := platformName(s.Platform); p != "" {
		out += " • " + p
	}
	return out
}

func seekerOptions(list []repository.Seeker) []discordgo.SelectMenuOption {
	var out []discordgo.SelectMenuOption
	for _, s := range list {
		name := s.User.GlobalName
		if name == "" {
			name = s.User.Username
		}
		out = append(out, discordgo.SelectMenuOption{Label: presentation.CleanName(name, 90), Value: fmt.Sprint(s.User.ID)})
	}
	return out
}

func (a *App) lffPanel(ctx context.Context, sc moduleScope) (discord.PanelContent, error) {
	list, err := a.FactionHub.Seekers(ctx, sc.InstallationID, repository.SeekerLFF, 25)
	if err != nil {
		return discord.PanelContent{}, err
	}
	e := moduleEmbed(sc, "🔍 Looking for a faction", presentation.Crimson)
	e.Description = "Tell factions about yourself with **Post or update mine**. A post stays up for 30 days or until you join a faction, and you can take it down any time."
	if len(list) == 0 {
		e.Description += "\n\nNobody is looking right now."
	}
	for _, s := range list[:min(len(list), seekerPanelMax)] {
		parts := []string{}
		for _, x := range [][2]string{{"Experience", s.Experience}, {"Style", s.Playstyle}, {"Plays", s.Availability}, {"Wants", s.FactionType}} {
			if x[1] != "" {
				parts = append(parts, x[0]+": "+presentation.SafeName(x[1], 60))
			}
		}
		text := seekerSummary(s) + "\n" + strings.Join(parts, " • ")
		if presentation.EmbedLength(e)+len([]rune(text)) > 5200 {
			break
		}
		embedField(e, "Player", text, false)
	}
	rows := menuRow(moduleID(moduleModePrivate, "lffsee", sc.ServerID), "See a post and how to get in touch", seekerOptions(list))
	rows = append(rows, buttonRow(
		modButton(moduleModeOpen, "lff", sc.ServerID, "Post or update mine", discordgo.PrimaryButton),
		modButton(moduleModePrivate, "lffoff", sc.ServerID, "Take mine down", discordgo.SecondaryButton),
		modButton(moduleModePrivate, "inv", sc.ServerID, "My invitations", discordgo.SecondaryButton))...)
	return discord.PanelContent{Embed: e, Components: rows}, nil
}

func (a *App) freeAgentsPanel(ctx context.Context, sc moduleScope) (discord.PanelContent, error) {
	list, err := a.FactionHub.Seekers(ctx, sc.InstallationID, repository.SeekerFreeAgent, 25)
	if err != nil {
		return discord.PanelContent{}, err
	}
	e := moduleEmbed(sc, "🎯 Free agents", presentation.Crimson)
	e.Description = "Players who said they are open to invitations. Nobody is listed on their own: you add yourself with **List me** and leave with **Remove me**."
	if len(list) == 0 {
		e.Description += "\n\nNobody is listed right now."
	}
	var lines []string
	for _, s := range list[:min(len(list), seekerPanelMax)] {
		line := seekerSummary(s)
		if s.PlayerID != 0 {
			st, err := a.Stats.GetPlayerProfileByPlayerID(ctx, sc.GuildRowID, s.PlayerID)
			if err != nil {
				return discord.PanelContent{}, err
			}
			line += fmt.Sprintf("\n%s kills • %s K/D", presentation.FormatThousands(st.Kills), presentation.FormatKD(st.KD()))
		}
		if s.Availability != "" {
			line += " • " + presentation.SafeName(s.Availability, 60)
		}
		lines = append(lines, line)
	}
	if len(lines) > 0 {
		e.Description += "\n\n" + joinLines(lines, 3300)
	}
	rows := menuRow(moduleID(moduleModePrivate, "fasee", sc.ServerID), "See a player and invite them", seekerOptions(list))
	rows = append(rows, buttonRow(
		modButton(moduleModeOpen, "fa", sc.ServerID, "List me", discordgo.PrimaryButton),
		modButton(moduleModePrivate, "faoff", sc.ServerID, "Remove me", discordgo.SecondaryButton),
		modButton(moduleModePrivate, "inv", sc.ServerID, "My invitations", discordgo.SecondaryButton))...)
	return discord.PanelContent{Embed: e, Components: rows}, nil
}

func openSeeker(kind string) func(context.Context, *modulePress) {
	return func(ctx context.Context, m *modulePress) {
		// The current post fills the form. When it can't be read in time, an empty form is fine:
		// nothing is overwritten until the player sends it.
		old, _ := m.a.FactionHub.SeekerOf(ctx, m.scope.InstallationID, kind, m.user.ID)
		if old == nil {
			old = &repository.Seeker{}
		}
		if kind == repository.SeekerFreeAgent {
			m.form("List me as a free agent", "fasave",
				formField{id: "when", label: "When you play", hint: "For example evenings and weekends", max: 100, required: true, value: old.Availability},
				formField{id: "style", label: "How you play", max: 100, value: old.Playstyle},
				formField{id: "contact", label: "How to reach you", hint: "Your Discord name is shown anyway", max: 100, value: old.Contact})
			return
		}
		m.form("Looking for a faction", "lffsave",
			formField{id: "exp", label: "Experience", hint: "For example 800 hours on console", max: 100, required: true, value: old.Experience},
			formField{id: "style", label: "How you play", hint: "PvP, building, looting…", max: 100, required: true, value: old.Playstyle},
			formField{id: "when", label: "When you play", max: 100, required: true, value: old.Availability},
			formField{id: "type", label: "What faction you want", max: 100, value: old.FactionType},
			formField{id: "contact", label: "How to reach you", hint: "Your Discord name is shown anyway", max: 100, value: old.Contact})
	}
}

func oneLine(raw string) string { return strings.Join(strings.Fields(raw), " ") }

func saveSeeker(kind string) func(context.Context, *modulePress) {
	return func(ctx context.Context, m *modulePress) {
		s := repository.Seeker{User: repository.HubUser{ID: m.user.ID}, Experience: oneLine(m.field("exp")), Playstyle: oneLine(m.field("style")), Availability: oneLine(m.field("when")), FactionType: oneLine(m.field("type")), Contact: oneLine(m.field("contact"))}
		if err := m.a.FactionHub.SaveSeeker(ctx, m.scope.InstallationID, kind, s); err != nil {
			if errors.Is(err, factionhub.ErrAlreadyInFaction) {
				m.say("You're already in a faction on this server.")
				return
			}
			m.failed("save your post", err)
			return
		}
		m.a.modulesChanged(m.scope.InstallationID, seekerType(kind))
		text := "You're on the list. Factions can see you now."
		if _, err := m.a.Links.GetVerifiedPlayerByDiscord(ctx, m.scope.GuildRowID, m.discordID()); errors.Is(err, pgx.ErrNoRows) {
			text += " Link your gamertag to show it, and your stats, as well."
		}
		m.say(text)
	}
}

func removeSeeker(kind string) func(context.Context, *modulePress) {
	return func(ctx context.Context, m *modulePress) {
		removed, err := m.a.FactionHub.RemoveSeeker(ctx, m.scope.InstallationID, kind, m.user.ID)
		if err != nil {
			m.failed("remove your post", err)
			return
		}
		if !removed {
			m.say("You're not on the list.")
			return
		}
		m.a.modulesChanged(m.scope.InstallationID, seekerType(kind))
		m.say("You're off the list.")
	}
}

func showSeeker(kind string) func(context.Context, *modulePress) {
	return func(ctx context.Context, m *modulePress) {
		s, err := m.a.FactionHub.SeekerOf(ctx, m.scope.InstallationID, kind, m.arg(0))
		if err != nil {
			m.failed("load that player", err)
			return
		}
		if s == nil {
			m.say("That player isn't on the list anymore.")
			return
		}
		e := m.answerEmbed("🎯 "+userName(s.User), presentation.Crimson)
		e.Description = seekerSummary(*s) + "\nDiscord: <@" + s.User.DiscordUserID + ">"
		embedField(e, "Experience", presentation.EscapeMarkdown(s.Experience), true)
		embedField(e, "Style", presentation.EscapeMarkdown(s.Playstyle), true)
		embedField(e, "Plays", presentation.EscapeMarkdown(s.Availability), true)
		embedField(e, "Wants", presentation.EscapeMarkdown(s.FactionType), true)
		embedField(e, "Contact", presentation.EscapeMarkdown(s.Contact), true)
		if s.PlayerID != 0 {
			st, err := m.a.Stats.GetPlayerProfileByPlayerID(ctx, m.scope.GuildRowID, s.PlayerID)
			if err != nil {
				m.failed("load that player", err)
				return
			}
			embedField(e, "Kills", presentation.FormatThousands(st.Kills), true)
			embedField(e, "Deaths", presentation.FormatThousands(st.Deaths), true)
			embedField(e, "K/D", presentation.FormatKD(st.KD()), true)
		}
		embedField(e, "Updated", presentation.Timestamp(s.UpdatedAt, 'R'), true)
		var rows []discordgo.MessageComponent
		if my, err := m.a.FactionHub.MyFaction(ctx, m.scope.OrganizationID, m.scope.InstallationID, m.user.ID); err == nil && my.Faction != nil && factionhub.CanManageApplications(my.Member.RoleKey) {
			rows = buttonRow(modButton(moduleModeUpdate, "seekinv", m.scope.ServerID, "Invite to ["+presentation.CleanName(my.Faction.Tag, 8)+"]", discordgo.SuccessButton, kind, s.User.ID))
		}
		m.show("", e, rows)
	}
}

// inviteSeeker invites a listed player to the presser's own faction. The player must still be on
// the list: the button can't be used to invite anyone else.
func inviteSeeker(ctx context.Context, m *modulePress) {
	if len(m.args) != 2 || (m.args[0] != repository.SeekerLFF && m.args[0] != repository.SeekerFreeAgent) {
		m.say(discord.ReplyButtonExpired)
		return
	}
	my, ok := m.myFaction(ctx)
	if !ok {
		return
	}
	if my.Faction == nil {
		m.say("You're not in a faction on this server.")
		return
	}
	s, err := m.a.FactionHub.SeekerOf(ctx, m.scope.InstallationID, m.args[0], m.arg(1))
	if err != nil {
		m.failed("send the invitation", err)
		return
	}
	if s == nil {
		m.say("That player isn't on the list anymore.")
		return
	}
	if err := m.a.FactionHub.InvitePlayer(ctx, m.scope.OrganizationID, m.scope.InstallationID, my.Faction.ID, m.user.ID, s.User.ID); err != nil {
		m.factionFailed("send the invitation", err)
		return
	}
	m.say(userName(s.User) + " has your invitation. They answer it with **My invitations**.")
}
