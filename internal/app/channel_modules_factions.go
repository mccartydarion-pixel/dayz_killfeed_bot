package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/channelmodules"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/entitlements"
	"github.com/yourname/dayz-killfeed/internal/factionhub"
	"github.com/yourname/dayz-killfeed/internal/factionstats"
	"github.com/yourname/dayz-killfeed/internal/presentation"
	"github.com/yourname/dayz-killfeed/internal/progression"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The eight faction channels. Everything shown comes from the Faction Hub, its statistics, the war
// repository and the territory records; nothing here keeps a second copy of a faction.

// factionModuleTypes are the panels a change to a faction or its members can alter.
var factionModuleTypes = []string{channelmodules.FactionRegistration, channelmodules.FactionRosters, channelmodules.ReigningFaction, channelmodules.FactionRankings,
	channelmodules.FactionHistory, channelmodules.FactionRecruitment, channelmodules.LookingForFaction, channelmodules.FreeAgents}

func factionActions() map[string]moduleAction {
	const (
		reg, ros, rank  = channelmodules.FactionRegistration, channelmodules.FactionRosters, channelmodules.FactionRankings
		war, terr, raid = channelmodules.WarDeclarations, channelmodules.TerritoryControl, channelmodules.RaidReports
		hist            = channelmodules.FactionHistory
	)
	o, p, u := moduleModeOpen, moduleModePrivate, moduleModeUpdate
	return map[string]moduleAction{
		"reg":      {mode: o, typ: reg, run: openRegistration},
		"regsave":  {mode: p, typ: reg, run: saveRegistration},
		"regmine":  {mode: p, typ: reg, run: showMyRegistration},
		"regdrop":  {mode: u, typ: reg, run: withdrawRegistration},
		"regnext":  {mode: p, typ: reg, staff: true, run: reviewRegistrations},
		"regok":    {mode: u, typ: reg, staff: true, run: decideRegistration(true)},
		"regno":    {mode: u, typ: reg, staff: true, run: decideRegistration(false)},
		"invite":   {mode: u, run: inviteFromMenu},
		"roster":   {mode: p, typ: ros, run: showRoster},
		"rpage":    {mode: p, typ: ros, run: showRosterMenu},
		"rnext":    {mode: u, typ: ros, run: showRosterMenu},
		"profile":  {mode: p, run: showFactionProfile},
		"rank":     {mode: p, typ: rank, run: showRankings},
		"rankto":   {mode: u, typ: rank, run: showRankings},
		"war":      {mode: o, typ: war, run: openWar},
		"warsave":  {mode: p, typ: war, run: declareWar},
		"warmine":  {mode: p, typ: war, run: showMyWars},
		"warhist":  {mode: p, typ: war, run: showWarHistory},
		"warok":    {mode: u, typ: war, run: changeWar("accept")},
		"warno":    {mode: u, typ: war, run: changeWar("decline")},
		"warend":   {mode: u, typ: war, run: changeWar("end")},
		"warstop":  {mode: u, typ: war, staff: true, run: changeWar("cancel")},
		"claim":    {mode: p, typ: terr, run: openClaim},
		"claimz":   {mode: u, typ: terr, run: saveClaim},
		"terrhist": {mode: p, typ: terr, run: showTerritoryHistory},
		"terrnext": {mode: p, typ: terr, staff: true, run: reviewClaims},
		"terrok":   {mode: u, typ: terr, staff: true, run: decideClaim(true)},
		"terrno":   {mode: u, typ: terr, staff: true, run: decideClaim(false)},
		"terrset":  {mode: p, typ: terr, staff: true, run: pickZone},
		"terrz":    {mode: u, typ: terr, staff: true, run: pickHolder},
		"terrpg":   {mode: u, typ: terr, staff: true, run: pickHolder},
		"terrf":    {mode: u, typ: terr, staff: true, run: setHolder},
		"raid":     {mode: o, typ: raid, run: openRaid},
		"raidsave": {mode: p, typ: raid, run: saveRaid},
		"raidend":  {mode: u, typ: raid, run: setRaidOutcome},
		"raidnext": {mode: p, typ: raid, staff: true, run: reviewRaids},
		"raidok":   {mode: u, typ: raid, staff: true, run: decideRaid(true)},
		"raidno":   {mode: u, typ: raid, staff: true, run: decideRaid(false)},
		"hist":     {mode: p, typ: hist, run: showHistory},
		"histto":   {mode: u, typ: hist, run: showHistory},
	}
}

func factionTitle(tag, name string) string {
	return "**" + presentation.SafeName("["+tag+"] "+name, 48) + "**"
}

func safeLabel(label string) string { return "**" + presentation.SafeName(label, 48) + "**" }

func userName(u repository.HubUser) string {
	name := u.GlobalName
	if name == "" {
		name = u.Username
	}
	return presentation.SafeName(name, 32)
}

func memberName(m repository.HubMember) string {
	if m.Gamertag != nil && *m.Gamertag != "" {
		return presentation.SafeName(*m.Gamertag, 32)
	}
	return userName(m.User)
}

// factionErrorText turns a Faction Hub refusal into a reply; unknown errors get "try again".
func factionErrorText(err error) string {
	var invalid *factionhub.ValidationError
	switch {
	case errors.As(err, &invalid):
		return "That didn't go through: " + strings.Join(invalid.Issues, "; ")
	case errors.Is(err, factionhub.ErrNameTaken):
		return "Another faction already has that name."
	case errors.Is(err, factionhub.ErrTagTaken):
		return "Another faction already has that tag."
	case errors.Is(err, factionhub.ErrAlreadyInFaction):
		return "That needs someone who isn't in a faction on this server yet."
	case errors.Is(err, factionhub.ErrForbidden):
		return "Only a faction's leader or officers can do that."
	case errors.Is(err, factionhub.ErrNotFound):
		return "That faction no longer exists."
	case errors.Is(err, factionhub.ErrNotPending), errors.Is(err, repository.ErrRequestClosed):
		return "That was already handled."
	case errors.Is(err, repository.ErrRequestOpen):
		return "There is already one waiting for an answer."
	case errors.Is(err, repository.ErrTooManyOpen):
		return "Too many are still waiting for an answer. Try again once some are handled."
	case errors.Is(err, factionhub.ErrNoServer), errors.Is(err, factionhub.ErrInstallationInert):
		return "This server's Champion setup isn't finished, so factions are paused."
	}
	return discord.ReplyTryAgain
}

func (m *modulePress) factionFailed(what string, err error) {
	text := factionErrorText(err)
	if text == discord.ReplyTryAgain {
		slog.Warn("component=channel_modules", "event", "action_failed", "action", what, "installation_id", m.scope.InstallationID, "err", err.Error())
	}
	m.say(text)
}

// myFaction is the presser's own standing on this server, read now.
func (m *modulePress) myFaction(ctx context.Context) (*repository.HubMyFaction, bool) {
	my, err := m.a.FactionHub.MyFaction(ctx, m.scope.OrganizationID, m.scope.InstallationID, m.user.ID)
	if err != nil {
		m.factionFailed("load your faction", err)
		return nil, false
	}
	return my, true
}

func (m *modulePress) leads(my *repository.HubMyFaction) bool {
	return my != nil && my.Faction != nil && my.Member != nil && my.Member.RoleKey == factionhub.RoleLeader
}

func (a *App) factionChanged(sc moduleScope, factionID int64) {
	if a.FactionHubStats != nil {
		a.FactionHubStats.Invalidate(sc.OrganizationID, sc.InstallationID, factionID)
	}
	a.modulesChanged(sc.InstallationID, factionModuleTypes...)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), factionTimeout)
		defer cancel()
		a.refreshFactionRecruit(ctx, sc.OrganizationID, sc.InstallationID, factionID)
	}()
}

// allFactions lists the server's factions; the panels show the first maxPanelFactions.
const maxPanelFactions = 100

func (a *App) allFactions(ctx context.Context, sc moduleScope, recruiting bool) ([]repository.HubFaction, error) {
	list, _, err := a.FactionHub.Directory(ctx, sc.OrganizationID, sc.InstallationID, repository.HubDirectoryQuery{Limit: maxPanelFactions})
	if !recruiting || err != nil {
		return list, err
	}
	// The directory's own filter means "join at once"; here a faction that takes applications is
	// recruiting too.
	out := list[:0]
	for _, f := range list {
		if f.RecruitmentStatus != factionhub.RecruitmentClosed {
			out = append(out, f)
		}
	}
	return out, nil
}

func factionOptions(list []repository.HubFaction) []discordgo.SelectMenuOption {
	var out []discordgo.SelectMenuOption
	for _, f := range list {
		out = append(out, discordgo.SelectMenuOption{Label: presentation.CleanName("["+f.Tag+"] "+f.Name, 90), Value: fmt.Sprint(f.ID), Description: presentation.Plural(int64(f.MemberCount), "member", "members")})
	}
	return out
}

// --- faction registration ---------------------------------------------------------------------

func (a *App) factionLimit(ctx context.Context, organizationID int64) (int, error) {
	if !entitlements.Enforced() {
		return 0, nil
	}
	plan, err := a.organizationPlan(ctx, organizationID)
	if err != nil {
		return 0, err
	}
	return entitlements.FactionLimit(plan), nil
}

func (a *App) registrationPanel(ctx context.Context, sc moduleScope) (discord.PanelContent, error) {
	set, err := a.FactionHub.ChannelSettings(ctx, sc.InstallationID)
	if err != nil {
		return discord.PanelContent{}, err
	}
	_, waiting, err := a.FactionHub.PendingRegistrations(ctx, sc.InstallationID, 1)
	if err != nil {
		return discord.PanelContent{}, err
	}
	limit, err := a.factionLimit(ctx, sc.OrganizationID)
	if err != nil {
		return discord.PanelContent{}, err
	}
	e := moduleEmbed(sc, "🏳️ Register a faction", presentation.Crimson)
	e.Description = "Start your own faction and lead it. Press **Register a faction**, choose a name and a tag, and invite your first members."
	rules := []string{
		fmt.Sprintf("Name up to %d characters, tag up to %d. Both must be unused on this server.", factionhub.MaxNameLen, factionhub.MaxTagLen),
		"One faction per person. Leave your current one before you start another.",
		"You become the leader. You can promote officers and hand over the leadership later.",
	}
	if limit > 0 {
		rules = append(rules, fmt.Sprintf("This server has room for %s.", presentation.Plural(int64(limit), "faction", "factions")))
	}
	embedField(e, "Rules", "• "+strings.Join(rules, "\n• "), false)
	if set.RegistrationApproval {
		text := "Staff review every new faction before it starts."
		if waiting > 0 {
			text += "\n" + presentation.Plural(int64(waiting), "registration is", "registrations are") + " waiting for review."
		}
		embedField(e, "Approval", text, false)
	} else if waiting > 0 {
		embedField(e, "Approval", presentation.Plural(int64(waiting), "registration", "registrations")+" sent earlier still waiting for staff.", false)
	}
	embedField(e, "Logo and colours", "Add them on the website once your faction exists.", false)
	buttons := []discordgo.MessageComponent{
		modButton(moduleModeOpen, "reg", sc.ServerID, "Register a faction", discordgo.SuccessButton),
		modButton(moduleModePrivate, "regmine", sc.ServerID, "My faction", discordgo.SecondaryButton),
	}
	// Also with approval switched off, until every registration that was waiting has its answer.
	if set.RegistrationApproval || waiting > 0 {
		buttons = append(buttons, modButton(moduleModePrivate, "regnext", sc.ServerID, "Review (staff)", discordgo.SecondaryButton))
	}
	return discord.PanelContent{Embed: e, Components: buttonRow(buttons...)}, nil
}

func openRegistration(_ context.Context, m *modulePress) {
	m.form("Register a faction", "regsave",
		formField{id: "name", label: "Faction name", max: factionhub.MaxNameLen, required: true},
		formField{id: "tag", label: "Tag", hint: "Shown as [TAG]", max: factionhub.MaxTagLen, required: true},
		formField{id: "about", label: "Description", hint: "Who you are and how you play", max: factionhub.MaxDescriptionLen, long: true},
		formField{id: "recruit", label: "Recruiting: open, invite only or closed", hint: "Closed when left empty", max: 20})
}

func recruitmentFromText(raw string) (string, bool) {
	switch strings.NewReplacer(" ", "", "_", "", "-", "").Replace(strings.ToLower(raw)) {
	case "", "closed", "no":
		return factionhub.RecruitmentClosed, true
	case "open", "yes":
		return factionhub.RecruitmentOpen, true
	case "inviteonly", "invite":
		return factionhub.RecruitmentInviteOnly, true
	}
	return "", false
}

func saveRegistration(ctx context.Context, m *modulePress) {
	status, ok := recruitmentFromText(m.field("recruit"))
	if !ok {
		m.say("Recruiting must be **open**, **invite only** or **closed**.")
		return
	}
	in, err := normalizeFactionInput(createFactionRequest{Name: m.field("name"), Tag: m.field("tag"), Description: m.field("about"), RecruitmentStatus: status})
	if err != nil {
		m.factionFailed("register the faction", err)
		return
	}
	set, err := m.a.FactionHub.ChannelSettings(ctx, m.scope.InstallationID)
	if err != nil {
		m.failed("register the faction", err)
		return
	}
	if set.RegistrationApproval {
		if _, err := m.a.FactionHub.RequestRegistration(ctx, m.scope.OrganizationID, m.scope.InstallationID, m.user.ID, in); err != nil {
			m.factionFailed("register the faction", err)
			return
		}
		m.a.modulesChanged(m.scope.InstallationID, channelmodules.FactionRegistration)
		m.say(fmt.Sprintf("Your registration of %s is with staff. Press **My faction** here to see where it stands.", factionTitle(in.Tag, in.Name)))
		return
	}
	limit, err := m.a.factionLimit(ctx, m.scope.OrganizationID)
	if err != nil {
		m.failed("register the faction", err)
		return
	}
	f, err := m.a.FactionHub.CreateFactionWithLimit(ctx, m.scope.OrganizationID, m.scope.InstallationID, m.user.ID, in, limit)
	if errors.Is(err, factionhub.ErrFactionLimitReached) {
		m.say("This server has no room for another faction.")
		return
	}
	if err != nil {
		m.factionFailed("register the faction", err)
		return
	}
	slog.Info("component=channel_modules", "event", "faction_registered", "installation_id", m.scope.InstallationID, "faction_id", f.ID)
	m.a.factionChanged(m.scope, f.ID)
	m.show(fmt.Sprintf("%s is registered and you lead it. Choose who to invite first, and add your logo and colours on the website.", factionTitle(f.Tag, f.Name)), nil, m.leaderControls(f.ID))
}

// leaderControls let a faction's leader invite people and open its page.
func (m *modulePress) leaderControls(factionID int64) []discordgo.MessageComponent {
	one := 1
	return append(buttonRow(discordgo.SelectMenu{MenuType: discordgo.UserSelectMenu, CustomID: moduleID(moduleModeUpdate, "invite", m.scope.ServerID), Placeholder: "Invite members", MinValues: &one, MaxValues: 10}),
		buttonRow(discordgo.Button{Label: "Logo, colours and settings", Style: discordgo.LinkButton, URL: fmt.Sprintf("%s/dashboard/player/factions/%d", m.a.siteURL(), factionID)})...)
}

// inviteFromMenu invites the chosen Discord members to the presser's own faction. The names come
// from Discord's own member data for the menu, never from the ID.
func inviteFromMenu(ctx context.Context, m *modulePress) {
	my, ok := m.myFaction(ctx)
	if !ok {
		return
	}
	if my.Faction == nil {
		m.say("You're not in a faction on this server.")
		return
	}
	data := m.i.MessageComponentData()
	sent, notes := 0, []string{}
	for n, id := range data.Values {
		if n == 10 {
			break
		}
		u := data.Resolved.Users[id]
		if u == nil || u.Bot || id == m.discordID() {
			continue
		}
		text := ""
		user, err := m.a.SaaSUsers.EnsureDiscordUser(ctx, u.ID, u.Username, u.GlobalName, u.Avatar)
		if err == nil {
			err = m.a.FactionHub.InvitePlayer(ctx, m.scope.OrganizationID, m.scope.InstallationID, my.Faction.ID, m.user.ID, user.ID)
		}
		switch {
		case err == nil:
			sent++
			continue
		case errors.Is(err, factionhub.ErrForbidden):
			m.say(factionErrorText(err))
			return
		case errors.Is(err, factionhub.ErrAlreadyInFaction):
			text = "is already in a faction"
		case errors.Is(err, repository.ErrRequestOpen):
			text = "already has an invitation"
		case errors.Is(err, repository.ErrTooManyOpen):
			text = fmt.Sprintf("couldn't be invited: too many invitations are still open. Each one runs out after %d days", repository.InviteDays)
		default:
			slog.Warn("component=channel_modules", "event", "invite_failed", "installation_id", m.scope.InstallationID, "err", err.Error())
			text = "couldn't be invited right now"
		}
		notes = append(notes, "• "+presentation.SafeName(u.Username, 32)+" "+text)
	}
	text := fmt.Sprintf("%s to %s sent.", presentation.Plural(int64(sent), "invitation", "invitations"), factionTitle(my.Faction.Tag, my.Faction.Name))
	if sent > 0 {
		text += fmt.Sprintf(" They answer within %d days with **My invitations** in the recruitment channels or **My faction** in the registration channel.", repository.InviteDays)
	}
	if len(notes) > 0 {
		text += "\n" + strings.Join(notes, "\n")
	}
	m.show(text, nil, m.leaderControls(my.Faction.ID))
}

func showMyRegistration(ctx context.Context, m *modulePress) {
	my, ok := m.myFaction(ctx)
	if !ok {
		return
	}
	if my.Faction != nil {
		text := fmt.Sprintf("You're in %s as %s.", factionTitle(my.Faction.Tag, my.Faction.Name), strings.ToLower(my.Member.RoleKey))
		if factionhub.CanManageApplications(my.Member.RoleKey) {
			m.show(text, nil, m.leaderControls(my.Faction.ID))
			return
		}
		m.say(text)
		return
	}
	q, err := m.a.FactionHub.UserRegistration(ctx, m.scope.InstallationID, m.user.ID)
	if err != nil {
		m.failed("load your registration", err)
		return
	}
	if q != nil {
		m.show(fmt.Sprintf("%s is waiting for staff since %s.", factionTitle(q.Input.Tag, q.Input.Name), presentation.Timestamp(q.CreatedAt, 'R')), nil,
			buttonRow(modButton(moduleModeUpdate, "regdrop", m.scope.ServerID, "Withdraw it", discordgo.DangerButton)))
		return
	}
	if m.showInvites(ctx, true) {
		return
	}
	m.say("You're not in a faction on this server, and nothing of yours is waiting.")
}

func withdrawRegistration(ctx context.Context, m *modulePress) {
	if err := m.a.FactionHub.WithdrawRegistration(ctx, m.scope.InstallationID, m.user.ID); err != nil {
		m.factionFailed("withdraw the registration", err)
		return
	}
	m.a.modulesChanged(m.scope.InstallationID, channelmodules.FactionRegistration)
	m.say("Your registration is withdrawn.")
}

func reviewRegistrations(ctx context.Context, m *modulePress) {
	list, total, err := m.a.FactionHub.PendingRegistrations(ctx, m.scope.InstallationID, 1)
	if err != nil {
		m.failed("load the registrations", err)
		return
	}
	if len(list) == 0 {
		m.say("No registration is waiting.")
		return
	}
	q := list[0]
	e := m.answerEmbed("🏳️ Registration to review", presentation.Amber)
	e.Description = factionTitle(q.Input.Tag, q.Input.Name)
	if q.Input.Description != "" {
		e.Description += "\n" + presentation.EscapeMarkdown(q.Input.Description)
	}
	embedField(e, "Leader", userName(q.User)+" (<@"+q.User.DiscordUserID+">)", true)
	embedField(e, "Recruiting", presentation.EnumLabel(q.Input.RecruitmentStatus), true)
	embedField(e, "Sent", presentation.Timestamp(q.CreatedAt, 'R'), true)
	embedField(e, "Waiting", presentation.FormatThousands(int64(total)), true)
	m.show("", e, buttonRow(modButton(moduleModeUpdate, "regok", m.scope.ServerID, "Approve", discordgo.SuccessButton, q.ID), modButton(moduleModeUpdate, "regno", m.scope.ServerID, "Decline", discordgo.DangerButton, q.ID)))
}

func decideRegistration(approve bool) func(context.Context, *modulePress) {
	return func(ctx context.Context, m *modulePress) {
		limit, err := m.a.factionLimit(ctx, m.scope.OrganizationID)
		if err != nil {
			m.failed("review the registration", err)
			return
		}
		q, f, err := m.a.FactionHub.ReviewRegistration(ctx, m.scope.OrganizationID, m.scope.InstallationID, m.arg(0), approve, m.discordID(), limit)
		next := buttonRow(modButton(moduleModePrivate, "regnext", m.scope.ServerID, "Next registration", discordgo.SecondaryButton))
		switch {
		case errors.Is(err, factionhub.ErrFactionLimitReached):
			m.show("The plan's faction limit is reached, so this one stays waiting.", nil, next)
			return
		case err != nil:
			m.factionFailed("review the registration", err)
			return
		}
		label := factionTitle(q.Input.Tag, q.Input.Name)
		if f != nil {
			m.a.factionChanged(m.scope, f.ID)
			m.show(label+" is approved. "+userName(q.User)+" leads it.", nil, next)
			return
		}
		m.a.modulesChanged(m.scope.InstallationID, channelmodules.FactionRegistration)
		m.show(label+" is declined.", nil, next)
	}
}

// registrationNeedsStaff reports whether a faction may only start through staff: approval is on
// and the registration channel, where staff decide, is up.
func (a *App) registrationNeedsStaff(ctx context.Context, organizationID, installationID int64) (bool, error) {
	if a.ChannelModules == nil || a.FactionHub == nil {
		return false, nil
	}
	set, err := a.FactionHub.ChannelSettings(ctx, installationID)
	if err != nil || !set.RegistrationApproval {
		return false, err
	}
	on, err := a.ChannelModules.List(ctx, organizationID, installationID)
	return on[channelmodules.FactionRegistration].Enabled, err
}

// --- rosters ------------------------------------------------------------------------------------

// rosterText lists members by rank. online counts those the server log confirms as connected.
func rosterText(members []repository.RosterMember) (leader, officers, rest []string, online int) {
	for _, m := range members {
		name := memberName(m.HubMember)
		if m.Online {
			online++
			name = "🟢 " + name
		}
		switch m.RoleKey {
		case factionhub.RoleLeader:
			leader = append(leader, name)
		case factionhub.RoleOfficer:
			officers = append(officers, name)
		default:
			rest = append(rest, name)
		}
	}
	return leader, officers, rest, online
}

func joinNames(names []string, max int) string {
	for n := range names {
		if len(strings.Join(names[:n+1], " • ")) > max-20 {
			return strings.Join(names[:n], " • ") + fmt.Sprintf(" • and %d more", len(names)-n)
		}
	}
	return strings.Join(names, " • ")
}

func (a *App) rosterEmbed(sc moduleScope, f repository.HubFaction, members []repository.RosterMember, stats *factionstats.LeaderboardStats, nameMax int) *discordgo.MessageEmbed {
	leader, officers, rest, online := rosterText(members)
	e := &discordgo.MessageEmbed{Title: presentation.SafeName("["+f.Tag+"] "+f.Name, 60), Color: presentation.Gold, URL: fmt.Sprintf("%s/dashboard/player/factions/%d", a.siteURL(), f.ID)}
	if logo := toFactionLogo(f.Logo, a.assetBaseURL()); logo != nil {
		e.Thumbnail = &discordgo.MessageEmbedThumbnail{URL: logo.URL}
	}
	lines := []string{}
	add := func(label string, names []string) {
		if len(names) > 0 {
			lines = append(lines, "**"+label+"** "+joinNames(names, nameMax))
		}
	}
	add("Leader", leader)
	add("Officers", officers)
	add("Members", rest)
	count := presentation.Plural(int64(len(members)), "member", "members")
	if online > 0 {
		count += fmt.Sprintf(" • %d online", online)
	}
	if stats != nil {
		count += fmt.Sprintf(" • %s kills • %s K/D", presentation.FormatThousands(stats.Kills), presentation.FormatKD(stats.KDRatio))
	}
	e.Description = strings.Join(append(lines, count), "\n")
	return e
}

func (a *App) factionStandings(ctx context.Context, sc moduleScope, metric factionstats.LeaderboardMetric) ([]factionstats.LeaderboardEntry, error) {
	if a.FactionHubStats == nil {
		return nil, errors.New("faction statistics are not available")
	}
	board, err := a.FactionHubStats.GetFactionLeaderboard(ctx, sc.OrganizationID, sc.InstallationID, factionstats.LeaderboardQuery{Metric: metric, Limit: factionstats.MaxLeaderboardLimit})
	if err != nil {
		return nil, err
	}
	return board.Items, nil
}

func statsByFaction(list []factionstats.LeaderboardEntry) map[int64]*factionstats.LeaderboardStats {
	out := map[int64]*factionstats.LeaderboardStats{}
	for n := range list {
		if list[n].HasTrackedActivity {
			out[list[n].Faction.FactionID] = &list[n].Stats
		}
	}
	return out
}

const rosterPanelFactions = 8

func (a *App) rostersPanel(ctx context.Context, sc moduleScope) (discord.PanelContent, error) {
	list, err := a.allFactions(ctx, sc, false)
	if err != nil {
		return discord.PanelContent{}, err
	}
	head := moduleEmbed(sc, "🛡️ Faction rosters", presentation.Crimson)
	if len(list) == 0 {
		head.Description = "No faction is registered on this server yet."
		return discord.PanelContent{Embed: head}, nil
	}
	standings, err := a.factionStandings(ctx, sc, factionstats.LeaderboardKills)
	if err != nil {
		return discord.PanelContent{}, err
	}
	stats := statsByFaction(standings)
	ids := []int64{}
	shown := list[:min(len(list), rosterPanelFactions)]
	for _, f := range shown {
		ids = append(ids, f.ID)
	}
	rosters, err := a.FactionHub.Rosters(ctx, sc.InstallationID, ids)
	if err != nil {
		return discord.PanelContent{}, err
	}
	head.Description = presentation.Plural(int64(len(list)), "faction plays", "factions play") + " on this server. 🟢 marks members the server log shows as online."
	embeds := []*discordgo.MessageEmbed{head}
	total := presentation.EmbedLength(head)
	for _, f := range shown {
		e := a.rosterEmbed(sc, f, rosters[f.ID], stats[f.ID], 260)
		if total += presentation.EmbedLength(e); total > presentation.LimitTotal-200 {
			break
		}
		embeds = append(embeds, e)
	}
	if len(embeds)-1 < len(list) {
		head.Description += fmt.Sprintf(" The newest %d are below; choose any other from the menu.", len(embeds)-1)
	}
	rows := menuRow(moduleID(moduleModePrivate, "roster", sc.ServerID), "Show a faction's full roster", factionOptions(list))
	if len(list) > 25 {
		rows = append(rows, buttonRow(modButton(moduleModePrivate, "rpage", sc.ServerID, "More factions", discordgo.SecondaryButton, 1))...)
	}
	return discord.PanelContent{Embeds: embeds, Components: rows}, nil
}

func showRosterMenu(ctx context.Context, m *modulePress) {
	list, err := m.a.allFactions(ctx, m.scope, false)
	if err != nil {
		m.factionFailed("load the factions", err)
		return
	}
	page := int(m.arg(0))
	if page < 0 || page*25 >= len(list) {
		page = 0
	}
	rows := menuRow(moduleID(moduleModePrivate, "roster", m.scope.ServerID), "Show a faction's full roster", factionOptions(list[page*25:]))
	if len(list) > 25 {
		rows = append(rows, buttonRow(modButton(moduleModeUpdate, "rnext", m.scope.ServerID, "More factions", discordgo.SecondaryButton, page+1))...)
	}
	m.show("Choose a faction.", nil, rows)
}

func showRoster(ctx context.Context, m *modulePress) {
	f, err := m.a.FactionHub.Get(ctx, m.scope.OrganizationID, m.scope.InstallationID, m.arg(0))
	if err != nil {
		m.factionFailed("load the roster", err)
		return
	}
	rosters, err := m.a.FactionHub.Rosters(ctx, m.scope.InstallationID, []int64{f.ID})
	if err != nil {
		m.failed("load the roster", err)
		return
	}
	standings, err := m.a.factionStandings(ctx, m.scope, factionstats.LeaderboardKills)
	if err != nil {
		m.failed("load the roster", err)
		return
	}
	m.show("", m.a.rosterEmbed(m.scope, *f, rosters[f.ID], statsByFaction(standings)[f.ID], 1200), nil)
}

// --- rankings and the reigning faction -----------------------------------------------------------

func metricLabel(metric factionstats.LeaderboardMetric) string {
	switch metric {
	case factionstats.LeaderboardKD:
		return "K/D"
	case factionstats.LeaderboardBountyValue:
		return "Bounty points claimed"
	}
	return presentation.EnumLabel(string(metric))
}

func metricValue(metric factionstats.LeaderboardMetric, v float64) string {
	if metric.IsDecimal() {
		return presentation.FormatKD(v)
	}
	return presentation.FormatThousands(int64(v))
}

func (a *App) rankingMetric(ctx context.Context, installationID int64) (factionstats.LeaderboardMetric, error) {
	set, err := a.FactionHub.ChannelSettings(ctx, installationID)
	if err != nil {
		return "", err
	}
	if metric, ok := factionstats.ParseLeaderboardMetric(set.RankingMetric); ok {
		return metric, nil
	}
	return factionstats.DefaultLeaderboardMetric, nil
}

func active(list []factionstats.LeaderboardEntry) []factionstats.LeaderboardEntry {
	out := list[:0:0]
	for _, e := range list {
		if e.HasTrackedActivity {
			out = append(out, e)
		}
	}
	return out
}

func (a *App) reigningPanel(ctx context.Context, sc moduleScope) (discord.PanelContent, error) {
	metric, err := a.rankingMetric(ctx, sc.InstallationID)
	if err != nil {
		return discord.PanelContent{}, err
	}
	all, err := a.factionStandings(ctx, sc, metric)
	if err != nil {
		return discord.PanelContent{}, err
	}
	list := active(all)
	e := moduleEmbed(sc, "👑 Reigning faction", presentation.Gold)
	if len(list) == 0 {
		e.Description = "No faction has fought yet. The first one with recorded kills takes this spot."
		return discord.PanelContent{Embed: e}, nil
	}
	top := list[0]
	if err := a.FactionHub.NoteReigning(ctx, sc.InstallationID, top.Faction.FactionID, "["+top.Faction.Tag+"] "+top.Faction.Name); err != nil {
		return discord.PanelContent{}, err
	}
	since, err := a.FactionHub.ReigningSince(ctx, sc.InstallationID, top.Faction.FactionID)
	if err != nil {
		return discord.PanelContent{}, err
	}
	e.Description = factionTitle(top.Faction.Tag, top.Faction.Name) + " leads this server's faction rankings by " + strings.ToLower(metricLabel(metric)) + "."
	if metric == factionstats.LeaderboardKD {
		e.Description = factionTitle(top.Faction.Tag, top.Faction.Name) + " leads this server's faction rankings by K/D."
	}
	if !since.IsZero() {
		e.Description += "\nOn top since " + presentation.Timestamp(since, 'D') + "."
	}
	if logo := toFactionLogo(top.Faction.Logo, a.assetBaseURL()); logo != nil {
		e.Image = &discordgo.MessageEmbedImage{URL: logo.URL}
	}
	embedField(e, "Position", "1 of "+presentation.FormatThousands(int64(len(all))), true)
	embedField(e, "Kills", presentation.FormatThousands(top.Stats.Kills), true)
	embedField(e, "Deaths", presentation.FormatThousands(top.Stats.Deaths), true)
	embedField(e, "K/D", presentation.FormatKD(top.Stats.KDRatio), true)
	embedField(e, "Members", presentation.FormatThousands(int64(top.Faction.MemberCount)), true)
	if metric != factionstats.LeaderboardKills && metric != factionstats.LeaderboardDeaths && metric != factionstats.LeaderboardKD {
		embedField(e, metricLabel(metric), metricValue(metric, top.Value), true)
	}
	period := "All time"
	if top.Faction.TrackingSince != nil {
		period = "Since " + presentation.Timestamp(*top.Faction.TrackingSince, 'D')
	}
	embedField(e, "Period", period, true)
	return discord.PanelContent{Embed: e, Components: buttonRow(modButton(moduleModePrivate, "profile", sc.ServerID, "Faction profile", discordgo.SecondaryButton, top.Faction.FactionID))}, nil
}

const rankingPage = 10

func rankingLines(list []factionstats.LeaderboardEntry, metric factionstats.LeaderboardMetric, before map[int64]int) []string {
	medals := map[int]string{1: "🥇", 2: "🥈", 3: "🥉"}
	var out []string
	for _, e := range list {
		place := medals[e.Rank]
		if place == "" {
			place = fmt.Sprintf("**%d.**", e.Rank)
		}
		line := fmt.Sprintf("%s %s • %s", place, factionTitle(e.Faction.Tag, e.Faction.Name), metricValue(metric, e.Value))
		if metric == factionstats.LeaderboardKills {
			line += fmt.Sprintf(" kills • %s K/D", presentation.FormatKD(e.Stats.KDRatio))
		}
		if was, ok := before[e.Faction.FactionID]; ok && was != e.Rank {
			if was > e.Rank {
				line += fmt.Sprintf(" • ▲ %d", was-e.Rank)
			} else {
				line += fmt.Sprintf(" • ▼ %d", e.Rank-was)
			}
		}
		out = append(out, line)
	}
	return out
}

func rankingOptions(list []factionstats.LeaderboardEntry) []discordgo.SelectMenuOption {
	var out []discordgo.SelectMenuOption
	for _, e := range list {
		out = append(out, discordgo.SelectMenuOption{Label: presentation.CleanName(fmt.Sprintf("%d. [%s] %s", e.Rank, e.Faction.Tag, e.Faction.Name), 90), Value: fmt.Sprint(e.Faction.FactionID)})
	}
	return out
}

func (a *App) rankingsPanel(ctx context.Context, sc moduleScope) (discord.PanelContent, error) {
	metric, err := a.rankingMetric(ctx, sc.InstallationID)
	if err != nil {
		return discord.PanelContent{}, err
	}
	all, err := a.factionStandings(ctx, sc, metric)
	if err != nil {
		return discord.PanelContent{}, err
	}
	list := active(all)
	e := moduleEmbed(sc, "🏆 Faction rankings", presentation.Gold)
	if len(list) == 0 {
		e.Description = "No faction has recorded activity yet. Rankings appear with the first kill by a faction member."
		return discord.PanelContent{Embed: e}, nil
	}
	ranks := map[int64]int{}
	for _, x := range list {
		ranks[x.Faction.FactionID] = x.Rank
	}
	before, err := a.FactionHub.RankChanges(ctx, sc.InstallationID, string(metric), ranks)
	if err != nil {
		return discord.PanelContent{}, err
	}
	e.Description = joinLines(rankingLines(list[:min(len(list), rankingPage)], metric, before), 3500)
	embedField(e, "Ranked by", metricLabel(metric)+" • all time", true)
	embedField(e, "Factions", presentation.FormatThousands(int64(len(all))), true)
	if len(before) > 0 {
		embedField(e, "Arrows", "Places gained or lost since the last day", true)
	}
	rows := menuRow(moduleID(moduleModePrivate, "profile", sc.ServerID), "Open a faction's profile", rankingOptions(list))
	rows = append(rows, buttonRow(modButton(moduleModePrivate, "rank", sc.ServerID, "Full rankings", discordgo.SecondaryButton, string(metric), 0))...)
	return discord.PanelContent{Embed: e, Components: rows}, nil
}

// showRankings pages through the whole ranking. The menu's value is a metric; otherwise the ID
// carries the metric and the page.
func showRankings(ctx context.Context, m *modulePress) {
	raw, page := "", 0
	if v := m.picked(); len(v) > 0 {
		raw = v[0]
	} else if len(m.args) > 0 {
		raw, page = m.args[0], int(m.arg(1))
	}
	metric, ok := factionstats.ParseLeaderboardMetric(raw)
	if !ok {
		m.say(discord.ReplyButtonExpired)
		return
	}
	all, err := m.a.factionStandings(ctx, m.scope, metric)
	if err != nil {
		m.failed("load the rankings", err)
		return
	}
	list := active(all)
	if len(list) == 0 {
		m.say("No faction has recorded activity yet.")
		return
	}
	pages := (len(list) + rankingPage - 1) / rankingPage
	page = max(0, min(page, pages-1))
	part := list[page*rankingPage : min(len(list), (page+1)*rankingPage)]
	e := m.answerEmbed("🏆 Faction rankings", presentation.Gold)
	e.Description = joinLines(rankingLines(part, metric, nil), 3500)
	embedField(e, "Ranked by", metricLabel(metric)+" • all time", true)
	embedField(e, "Page", fmt.Sprintf("%d of %d", page+1, pages), true)
	var metrics []discordgo.SelectMenuOption
	for _, x := range factionstats.LeaderboardMetrics {
		metrics = append(metrics, discordgo.SelectMenuOption{Label: metricLabel(x), Value: string(x), Default: x == metric})
	}
	rows := menuRow(moduleID(moduleModeUpdate, "rankto", m.scope.ServerID), "Rank by", metrics)
	prev := modButton(moduleModeUpdate, "rankto", m.scope.ServerID, "Previous", discordgo.SecondaryButton, string(metric), page-1)
	next := modButton(moduleModeUpdate, "rankto", m.scope.ServerID, "Next", discordgo.SecondaryButton, string(metric), page+1)
	prev.Disabled, next.Disabled = page == 0, page >= pages-1
	m.show("", e, append(rows, buttonRow(prev, next)...))
}

func showFactionProfile(ctx context.Context, m *modulePress) {
	f, err := m.a.FactionHub.Get(ctx, m.scope.OrganizationID, m.scope.InstallationID, m.arg(0))
	if err != nil {
		m.factionFailed("load the faction", err)
		return
	}
	embed, rows := m.a.recruitCard(ctx, *f)
	if m.a.FactionHubStats != nil {
		st, err := m.a.FactionHubStats.GetFactionStats(ctx, m.scope.OrganizationID, m.scope.InstallationID, f.ID)
		if err != nil {
			m.failed("load the faction", err)
			return
		}
		embedField(embed, "Kills", presentation.FormatThousands(st.Summary.Kills), true)
		embedField(embed, "Deaths", presentation.FormatThousands(st.Summary.Deaths), true)
		embedField(embed, "K/D", presentation.FormatKD(st.Summary.KDRatio), true)
	}
	m.show("", embed, rows)
}

// --- wars ----------------------------------------------------------------------------------------

func warLine(w repository.War) string {
	vs := safeLabel(w.FactionALabel) + " vs " + safeLabel(w.FactionBLabel)
	switch w.Status {
	case repository.WarPending:
		return vs + " • waiting for an answer"
	case repository.WarActive:
		if w.StartedAt != nil {
			return vs + " • since " + presentation.Timestamp(*w.StartedAt, 'D')
		}
		return vs
	case repository.WarEnded:
		out := fmt.Sprintf("%s • %d-%d", vs, w.ScoreA, w.ScoreB)
		if win := w.WinnerLabel(); win != "" {
			out += " • won by " + safeLabel(win)
		} else {
			out += " • draw"
		}
		if w.EndedAt != nil {
			out += " • " + presentation.Timestamp(*w.EndedAt, 'D')
		}
		return out
	}
	return vs + " • called off"
}

func (a *App) warsPanel(ctx context.Context, sc moduleScope) (discord.PanelContent, error) {
	open, err := a.Wars.InstallationWars(ctx, sc.InstallationID, []string{repository.WarActive, repository.WarPending}, 30)
	if err != nil {
		return discord.PanelContent{}, err
	}
	ended, err := a.Wars.InstallationWars(ctx, sc.InstallationID, []string{repository.WarEnded}, 5)
	if err != nil {
		return discord.PanelContent{}, err
	}
	var fighting, waiting, done []string
	for _, w := range open {
		if w.Status == repository.WarPending {
			waiting = append(waiting, warLine(w))
			continue
		}
		scoreA, scoreB, err := a.Wars.GetWarScore(ctx, sc.GuildRowID, w.ID)
		if err != nil {
			return discord.PanelContent{}, err
		}
		fighting = append(fighting, fmt.Sprintf("%s • **%d-%d**", warLine(w), scoreA, scoreB))
	}
	for _, w := range ended {
		done = append(done, warLine(w))
	}
	e := moduleEmbed(sc, "⚔️ War declarations", presentation.Crimson)
	e.Description = "A faction's leader declares war; the other leader accepts or declines. While a war runs, kills between the two factions count towards its score."
	if len(open) == 0 {
		e.Description += "\n\nNo war is running or waiting."
	}
	embedField(e, "Active wars", joinLines(fighting, presentation.LimitFieldValue), false)
	embedField(e, "Waiting for an answer", joinLines(waiting, presentation.LimitFieldValue), false)
	embedField(e, "Latest results", joinLines(done, presentation.LimitFieldValue), false)
	return discord.PanelContent{Embed: e, Components: buttonRow(
		modButton(moduleModeOpen, "war", sc.ServerID, "Declare war", discordgo.DangerButton),
		modButton(moduleModePrivate, "warmine", sc.ServerID, "My faction's wars", discordgo.SecondaryButton),
		modButton(moduleModePrivate, "warhist", sc.ServerID, "War history", discordgo.SecondaryButton))}, nil
}

func openWar(_ context.Context, m *modulePress) {
	m.form("Declare war", "warsave", formField{id: "tag", label: "Tag of the faction you challenge", max: factionhub.MaxTagLen + 2, required: true})
}

// factionByTag finds the one faction of this server with the tag.
func (m *modulePress) factionByTag(ctx context.Context, tag string) (repository.HubFactionRef, bool, error) {
	tag = strings.TrimSpace(strings.Trim(strings.TrimSpace(tag), "[]"))
	if tag == "" {
		return repository.HubFactionRef{}, false, nil
	}
	list, err := m.a.HubMembership.FactionsByTag(ctx, m.scope.GuildRowID, tag)
	for _, f := range list {
		if f.InstallationID == m.scope.InstallationID {
			return f, true, nil
		}
	}
	return repository.HubFactionRef{}, false, err
}

func declareWar(ctx context.Context, m *modulePress) {
	my, ok := m.myFaction(ctx)
	if !ok {
		return
	}
	if !m.leads(my) {
		m.say("Only a faction's leader can declare its wars.")
		return
	}
	target, found, err := m.factionByTag(ctx, m.field("tag"))
	switch {
	case err != nil:
		m.failed("look up the faction", err)
		return
	case !found:
		m.say("No faction on this server has that tag.")
		return
	case target.ID == my.Faction.ID:
		m.say("Your faction can't declare war on itself.")
		return
	}
	var seasonID, player int64
	if m.a.Seasons != nil {
		if s, _ := m.a.Seasons.GetActiveSeason(ctx, m.scope.GuildRowID); s != nil {
			seasonID = s.ID
		}
	}
	if my.Member.PlayerID != nil {
		player = *my.Member.PlayerID
	}
	w, err := m.a.Wars.Challenge(ctx, m.scope.InstallationID, seasonID, my.Faction.ID, target.ID, player)
	switch {
	case errors.Is(err, repository.ErrWarAlreadyOpen):
		m.say("These two factions already have a war running or waiting for an answer.")
		return
	case err != nil:
		m.failed("declare the war", err)
		return
	}
	m.a.modulesChanged(m.scope.InstallationID, channelmodules.WarDeclarations)
	m.say(fmt.Sprintf("⚔️ War on %s declared. It starts when their leader accepts it here.", safeLabel(w.FactionBLabel)))
}

func showMyWars(ctx context.Context, m *modulePress) {
	my, ok := m.myFaction(ctx)
	if !ok {
		return
	}
	staff := m.staff()
	if my.Faction == nil && !staff {
		m.say("You're not in a faction on this server.")
		return
	}
	open, err := m.a.Wars.InstallationWars(ctx, m.scope.InstallationID, []string{repository.WarActive, repository.WarPending}, 50)
	if err != nil {
		m.failed("load the wars", err)
		return
	}
	var lines []string
	var rows []discordgo.MessageComponent
	for _, w := range open {
		mine := my.Faction != nil && (w.FactionAID == my.Faction.ID || w.FactionBID == my.Faction.ID)
		if !mine && !staff {
			continue
		}
		lines = append(lines, fmt.Sprintf("**#%d** %s", w.ID, warLine(w)))
		var b []discordgo.MessageComponent
		short := fmt.Sprintf("#%d", w.ID)
		if m.leads(my) && w.Status == repository.WarPending && w.FactionBID == my.Faction.ID {
			b = append(b, modButton(moduleModeUpdate, "warok", m.scope.ServerID, "Accept "+short, discordgo.SuccessButton, w.ID), modButton(moduleModeUpdate, "warno", m.scope.ServerID, "Decline "+short, discordgo.DangerButton, w.ID))
		}
		if mine && m.leads(my) && w.Status == repository.WarActive {
			b = append(b, modButton(moduleModeUpdate, "warend", m.scope.ServerID, "End "+short, discordgo.SecondaryButton, w.ID))
		}
		if staff {
			b = append(b, modButton(moduleModeUpdate, "warstop", m.scope.ServerID, "Call off "+short+" (staff)", discordgo.SecondaryButton, w.ID))
		}
		if len(b) > 0 && len(rows) < 5 {
			rows = append(rows, buttonRow(b...)...)
		}
	}
	if len(lines) == 0 {
		m.say("No war is running or waiting.")
		return
	}
	e := m.answerEmbed("⚔️ Wars", presentation.Crimson)
	e.Description = joinLines(lines, 3500)
	m.show("", e, rows)
}

func changeWar(action string) func(context.Context, *modulePress) {
	return func(ctx context.Context, m *modulePress) {
		w, err := m.a.Wars.GetWar(ctx, m.scope.GuildRowID, m.arg(0))
		if err != nil || w.InstallationID != m.scope.InstallationID {
			m.say("That war no longer exists.")
			return
		}
		if action != "cancel" { // cancel is staff only, checked before this runs
			my, ok := m.myFaction(ctx)
			if !ok {
				return
			}
			if !m.leads(my) || (my.Faction.ID != w.FactionBID && (action != "end" || my.Faction.ID != w.FactionAID)) {
				m.say("Only the leader of a faction in this war can do that.")
				return
			}
		}
		done := ""
		switch action {
		case "accept":
			err, done = m.a.Wars.AcceptWar(ctx, m.scope.GuildRowID, w.ID), "⚔️ The war is on. Kills between the two factions now count."
		case "decline":
			err, done = m.a.Wars.DeclineWar(ctx, m.scope.GuildRowID, w.ID), "The war is declined."
		case "end":
			err, done = m.a.Wars.EndWar(ctx, m.scope.GuildRowID, w.ID), "🏁 The war is over. The result is on the board."
		default:
			err, done = m.a.Wars.CancelWar(ctx, m.scope.GuildRowID, w.ID), "The war is called off."
		}
		switch {
		case errors.Is(err, repository.ErrWarNotChanged):
			m.say("That war has changed since. Press **My faction's wars** again.")
			return
		case err != nil:
			m.failed("update the war", err)
			return
		}
		m.a.modulesChanged(m.scope.InstallationID, channelmodules.WarDeclarations, channelmodules.FactionHistory)
		m.say(done)
	}
}

func showWarHistory(ctx context.Context, m *modulePress) {
	list, err := m.a.Wars.InstallationWars(ctx, m.scope.InstallationID, []string{repository.WarEnded, repository.WarCancelled}, 20)
	if err != nil {
		m.failed("load the war history", err)
		return
	}
	if len(list) == 0 {
		m.say("No war has ended yet.")
		return
	}
	var lines []string
	for _, w := range list {
		lines = append(lines, "• "+warLine(w))
	}
	e := m.answerEmbed("⚔️ War history", presentation.Neutral)
	e.Description = joinLines(lines, 3500)
	m.show("", e, nil)
}

// --- territory ------------------------------------------------------------------------------------

func zoneName(mapKey, key string) string {
	for _, z := range progression.Zones(mapKey) {
		if z.Key == key {
			return z.Name
		}
	}
	return presentation.EnumLabel(key)
}

func zoneOptions(mapKey string) []discordgo.SelectMenuOption {
	var out []discordgo.SelectMenuOption
	for _, z := range progression.Zones(mapKey) {
		out = append(out, discordgo.SelectMenuOption{Label: presentation.CleanName(z.Name, 90), Value: z.Key})
	}
	return out
}

// noTerritories is what a map without zones (progression.Zones) shows instead of empty menus.
const noTerritories = "This server's map has no territories yet, so there is nothing to claim or hold here."

func (a *App) territoryPanel(ctx context.Context, sc moduleScope) (discord.PanelContent, error) {
	ts, err := a.Territory.Server(ctx, sc.ServerID)
	if err != nil {
		return discord.PanelContent{}, err
	}
	zones, _, err := a.territoryZones(ctx, ts, time.Now().UTC(), false)
	if err != nil {
		return discord.PanelContent{}, err
	}
	_, waiting, err := a.FactionHub.PendingTerritoryClaims(ctx, sc.InstallationID, 1)
	if err != nil {
		return discord.PanelContent{}, err
	}
	e := moduleEmbed(sc, "🚩 Territory control", presentation.Crimson)
	var lines []string
	for _, z := range zones {
		line := "**" + presentation.SafeName(z.Name, 40) + "** • free"
		if z.Holder != nil {
			line = "🚩 **" + presentation.SafeName(z.Name, 40) + "** • " + factionTitle(z.Holder.Tag, z.Holder.Name)
			if z.HeldSince != nil {
				if at, err := time.Parse(time.RFC3339, *z.HeldSince); err == nil {
					line += " since " + presentation.Timestamp(at, 'D')
				}
			}
		}
		lines = append(lines, line)
	}
	e.Description = joinLines(lines, 3500)
	buttons := []discordgo.MessageComponent{}
	mapped := len(progression.Zones(ts.MapKey)) > 0
	switch {
	case !mapped:
		e.Description = noTerritories
	case ts.Settings.Enabled:
		embedField(e, "How it changes hands", fmt.Sprintf("Territories are taken by fighting in them: a faction needs at least %s there within %s and more than any other. Staff can also decide.",
			presentation.Plural(int64(ts.Settings.MinKills), "counted kill", "counted kills"), presentation.Plural(int64(ts.Settings.WindowDays), "day", "days")), false)
		if waiting > 0 {
			embedField(e, "Claims", presentation.Plural(int64(waiting), "claim", "claims")+" sent earlier still waiting for staff.", false)
		}
	default:
		text := "Staff decide who holds a territory. A faction's leader claims one here, and staff approve or decline it. Nothing is detected automatically."
		if waiting > 0 {
			text += "\n" + presentation.Plural(int64(waiting), "claim is", "claims are") + " waiting for staff."
		}
		embedField(e, "How it changes hands", text, false)
		buttons = append(buttons, modButton(moduleModePrivate, "claim", sc.ServerID, "Claim a territory", discordgo.PrimaryButton))
	}
	buttons = append(buttons, modButton(moduleModePrivate, "terrhist", sc.ServerID, "History", discordgo.SecondaryButton))
	// Claims that were waiting before fighting decided, or before the map changed, still get an answer.
	if waiting > 0 || (mapped && !ts.Settings.Enabled) {
		buttons = append(buttons, modButton(moduleModePrivate, "terrnext", sc.ServerID, "Review claims (staff)", discordgo.SecondaryButton))
	}
	if mapped {
		buttons = append(buttons, modButton(moduleModePrivate, "terrset", sc.ServerID, "Set holder (staff)", discordgo.SecondaryButton))
	}
	return discord.PanelContent{Embed: e, Components: buttonRow(buttons...)}, nil
}

func (m *modulePress) territory(ctx context.Context) (repository.TerritoryServer, bool) {
	ts, err := m.a.Territory.Server(ctx, m.scope.ServerID)
	if err != nil {
		m.failed("load the territories", err)
		return ts, false
	}
	return ts, true
}

func openClaim(ctx context.Context, m *modulePress) {
	my, ok := m.myFaction(ctx)
	if !ok {
		return
	}
	ts, ok := m.territory(ctx)
	if !ok {
		return
	}
	if len(progression.Zones(ts.MapKey)) == 0 {
		m.say(noTerritories)
		return
	}
	if ts.Settings.Enabled {
		m.say("On this server territories are taken by fighting in them, not claimed.")
		return
	}
	if !m.leads(my) {
		m.say("Only a faction's leader can claim a territory.")
		return
	}
	m.show("Which territory does your faction claim?", nil, menuRow(moduleID(moduleModeUpdate, "claimz", m.scope.ServerID), "Choose a territory", zoneOptions(ts.MapKey)))
}

func validZone(mapKey, key string) bool {
	for _, z := range progression.Zones(mapKey) {
		if z.Key == key {
			return true
		}
	}
	return false
}

func saveClaim(ctx context.Context, m *modulePress) {
	my, ok := m.myFaction(ctx)
	if !ok {
		return
	}
	ts, ok := m.territory(ctx)
	if !ok {
		return
	}
	v := m.picked()
	switch {
	case ts.Settings.Enabled || len(v) == 0 || !validZone(ts.MapKey, v[0]):
		m.say(discord.ReplyButtonExpired)
		return
	case !m.leads(my):
		m.say("Only a faction's leader can claim a territory.")
		return
	}
	holds, err := m.a.Territory.Holds(ctx, m.scope.ServerID)
	if err != nil {
		m.failed("send the claim", err)
		return
	}
	if holds[v[0]].FactionID == my.Faction.ID {
		m.say("Your faction already holds that territory.")
		return
	}
	if err := m.a.FactionHub.ClaimTerritory(ctx, m.scope.InstallationID, m.scope.ServerID, v[0], my.Faction.ID, m.user.ID); err != nil {
		m.factionFailed("send the claim", err)
		return
	}
	m.a.modulesChanged(m.scope.InstallationID, channelmodules.TerritoryControl)
	m.say("Your claim on **" + presentation.SafeName(zoneName(ts.MapKey, v[0]), 40) + "** is with staff.")
}

func reviewClaims(ctx context.Context, m *modulePress) {
	ts, ok := m.territory(ctx)
	if !ok {
		return
	}
	list, total, err := m.a.FactionHub.PendingTerritoryClaims(ctx, m.scope.InstallationID, 1)
	if err != nil {
		m.failed("load the claims", err)
		return
	}
	if len(list) == 0 {
		m.say("No claim is waiting.")
		return
	}
	c := list[0]
	e := m.answerEmbed("🚩 Claim to review", presentation.Amber)
	e.Description = safeLabel(c.Faction) + " claims **" + presentation.SafeName(zoneName(ts.MapKey, c.ZoneKey), 40) + "**."
	embedField(e, "Sent", presentation.Timestamp(c.CreatedAt, 'R'), true)
	embedField(e, "Waiting", presentation.FormatThousands(int64(total)), true)
	m.show("", e, buttonRow(modButton(moduleModeUpdate, "terrok", m.scope.ServerID, "Approve", discordgo.SuccessButton, c.ID), modButton(moduleModeUpdate, "terrno", m.scope.ServerID, "Decline", discordgo.DangerButton, c.ID)))
}

// giveZone hands a zone to a faction (0 = nobody), whoever holds it now.
func (m *modulePress) giveZone(ctx context.Context, zone string, factionID int64) error {
	holds, err := m.a.Territory.Holds(ctx, m.scope.ServerID)
	if err != nil {
		return err
	}
	from := holds[zone].FactionID
	if from == factionID {
		return nil
	}
	ok, err := m.a.Territory.ChangeHolder(ctx, m.scope.ServerID, zone, from, factionID, time.Now().UTC())
	if err == nil && !ok {
		err = errors.New("the zone changed hands meanwhile")
	}
	return err
}

func decideClaim(approve bool) func(context.Context, *modulePress) {
	return func(ctx context.Context, m *modulePress) {
		c, err := m.a.FactionHub.ReviewTerritoryClaim(ctx, m.scope.InstallationID, m.arg(0), approve, m.discordID())
		if err != nil {
			m.factionFailed("review the claim", err)
			return
		}
		text := "The claim of " + safeLabel(c.Faction) + " is declined."
		if approve {
			if err := m.giveZone(ctx, c.ZoneKey, c.FactionID); err != nil {
				if back := m.a.FactionHub.ReopenTerritoryClaim(ctx, c.ID); back != nil {
					slog.Warn("component=channel_modules", "event", "claim_reopen_failed", "claim_id", c.ID, "err", back.Error())
				}
				m.failed("hand over the territory", err)
				return
			}
			text = safeLabel(c.Faction) + " now holds the territory."
		}
		m.a.modulesChanged(m.scope.InstallationID, channelmodules.TerritoryControl, channelmodules.FactionHistory)
		m.show(text, nil, buttonRow(modButton(moduleModePrivate, "terrnext", m.scope.ServerID, "Next claim", discordgo.SecondaryButton)))
	}
}

func pickZone(ctx context.Context, m *modulePress) {
	if ts, ok := m.territory(ctx); ok {
		if len(progression.Zones(ts.MapKey)) == 0 {
			m.say(noTerritories)
			return
		}
		m.show("Which territory?", nil, menuRow(moduleID(moduleModeUpdate, "terrz", m.scope.ServerID), "Choose a territory", zoneOptions(ts.MapKey)))
	}
}

// holderPage is how many factions one menu lists beside "Nobody"; Discord allows 25 entries.
const holderPage = 24

// pickHolder offers the factions a zone can go to, newest first. The zone was just chosen in the
// menu, or comes with "More factions" and the faction its list goes on after.
func pickHolder(ctx context.Context, m *modulePress) {
	ts, ok := m.territory(ctx)
	if !ok {
		return
	}
	zone, after := m.text(0), int64(0)
	if len(m.args) == 2 {
		after = m.arg(1)
	} else if v := m.picked(); len(v) > 0 {
		zone = v[0]
	}
	if !validZone(ts.MapKey, zone) || after < 0 {
		m.say(discord.ReplyButtonExpired)
		return
	}
	list, more, err := m.a.FactionHub.Directory(ctx, m.scope.OrganizationID, m.scope.InstallationID, repository.HubDirectoryQuery{AfterID: after, Limit: holderPage})
	if err != nil {
		m.factionFailed("load the factions", err)
		return
	}
	opts := append([]discordgo.SelectMenuOption{{Label: "Nobody (free it)", Value: "0"}}, factionOptions(list)...)
	rows := menuRow(moduleID(moduleModeUpdate, "terrf", m.scope.ServerID, zone), "Choose a faction", opts)
	switch {
	case more:
		rows = append(rows, buttonRow(modButton(moduleModeUpdate, "terrpg", m.scope.ServerID, "More factions", discordgo.SecondaryButton, zone, list[len(list)-1].ID))...)
	case after > 0:
		rows = append(rows, buttonRow(modButton(moduleModeUpdate, "terrpg", m.scope.ServerID, "Back to the first", discordgo.SecondaryButton, zone, 0))...)
	}
	m.show("Who holds **"+presentation.SafeName(zoneName(ts.MapKey, zone), 40)+"**?", nil, rows)
}

func setHolder(ctx context.Context, m *modulePress) {
	ts, ok := m.territory(ctx)
	if !ok {
		return
	}
	if len(m.args) != 1 || !validZone(ts.MapKey, m.args[0]) || len(m.picked()) == 0 {
		m.say(discord.ReplyButtonExpired)
		return
	}
	factionID, who := m.arg(1), "Nobody"
	if factionID != 0 {
		f, err := m.a.FactionHub.Get(ctx, m.scope.OrganizationID, m.scope.InstallationID, factionID)
		if err != nil {
			m.factionFailed("set the holder", err)
			return
		}
		who = factionTitle(f.Tag, f.Name)
	}
	if err := m.giveZone(ctx, m.args[0], factionID); err != nil {
		m.failed("set the holder", err)
		return
	}
	slog.Info("component=channel_modules", "event", "territory_set_by_staff", "installation_id", m.scope.InstallationID, "zone", m.args[0], "faction_id", factionID)
	m.a.modulesChanged(m.scope.InstallationID, channelmodules.TerritoryControl, channelmodules.FactionHistory)
	m.say(who + " now holds **" + presentation.SafeName(zoneName(ts.MapKey, m.args[0]), 40) + "**.")
}

func showTerritoryHistory(ctx context.Context, m *modulePress) {
	ts, ok := m.territory(ctx)
	if !ok {
		return
	}
	list, err := m.a.Territory.RecentCaptures(ctx, m.scope.ServerID, 20)
	if err != nil {
		m.failed("load the history", err)
		return
	}
	if len(list) == 0 {
		m.say("No territory has changed hands yet.")
		return
	}
	var lines []string
	for _, c := range list {
		line := fmt.Sprintf("• %s took **%s**", safeLabel(c.Faction), presentation.SafeName(zoneName(ts.MapKey, c.ZoneKey), 40))
		if c.PreviousTag != "" {
			line += " from " + safeLabel("["+c.PreviousTag+"]")
		}
		lines = append(lines, line+" • "+presentation.Timestamp(c.Since, 'D'))
	}
	e := m.answerEmbed("🚩 Territory history", presentation.Neutral)
	e.Description = joinLines(lines, 3500)
	m.show("", e, nil)
}

// --- raid reports -----------------------------------------------------------------------------------

func raidOutcome(o string) string {
	switch o {
	case "SUCCESS":
		return "raid succeeded"
	case "FAILED":
		return "raid held off"
	}
	return "outcome not given"
}

func raidLine(x repository.RaidReport) string {
	return fmt.Sprintf("%s raided %s at %s • %s • %s", safeLabel(x.Attacker), safeLabel(x.Defender), presentation.SafeName(x.Location, 60), raidOutcome(x.Outcome), presentation.Timestamp(x.RaidedOn.Add(12*time.Hour), 'D'))
}

func (a *App) raidsPanel(ctx context.Context, sc moduleScope) (discord.PanelContent, error) {
	list, total, err := a.FactionHub.RaidReports(ctx, sc.InstallationID, "VERIFIED", 8)
	if err != nil {
		return discord.PanelContent{}, err
	}
	_, waiting, err := a.FactionHub.RaidReports(ctx, sc.InstallationID, "PENDING", 1)
	if err != nil {
		return discord.PanelContent{}, err
	}
	e := moduleEmbed(sc, "💣 Raid reports", presentation.Crimson)
	e.Description = "Were you in a raid? Report it here. These are reports from players that staff have checked; Champion doesn't detect raids itself."
	if len(list) == 0 {
		e.Description += "\n\nNo raid has been confirmed yet."
	}
	var lines []string
	for _, x := range list {
		lines = append(lines, "✅ "+raidLine(x))
	}
	embedField(e, "Confirmed by staff", joinLines(lines, presentation.LimitFieldValue), false)
	embedField(e, "Confirmed", presentation.FormatThousands(int64(total)), true)
	embedField(e, "Waiting for staff", presentation.FormatThousands(int64(waiting)), true)
	return discord.PanelContent{Embed: e, Components: buttonRow(
		modButton(moduleModeOpen, "raid", sc.ServerID, "Report a raid", discordgo.PrimaryButton),
		modButton(moduleModePrivate, "raidnext", sc.ServerID, "Review (staff)", discordgo.SecondaryButton))}, nil
}

func openRaid(_ context.Context, m *modulePress) {
	m.form("Report a raid", "raidsave",
		formField{id: "attacker", label: "Who raided (faction tag or name)", max: 40, required: true},
		formField{id: "defender", label: "Who was raided (faction tag or name)", max: 40, required: true},
		formField{id: "place", label: "Area, for example a town", hint: "No coordinates, please", max: 60, required: true},
		formField{id: "date", label: "Date (year-month-day)", hint: "Today when left empty", max: 10},
		formField{id: "proof", label: "Proof", hint: "A link to a clip or picture, or what happened. Only staff see this.", max: 500, long: true, required: true})
}

// looksLikeCoordinates catches map positions: two numbers of three or more digits side by side.
var looksLikeCoordinates = regexp.MustCompile(`\d{3,}([.,]\d+)?\s*[^\p{L}\p{N}\s]?\s*[a-zA-Z:=]{0,3}\s*\d{3,}|\d{3,}[.,]\d+`)

func (m *modulePress) raidSide(ctx context.Context, raw string) (int64, string, error) {
	f, found, err := m.factionByTag(ctx, raw)
	if err != nil || found {
		return f.ID, f.Label(), err
	}
	return 0, presentation.CleanName(raw, 40), nil
}

func saveRaid(ctx context.Context, m *modulePress) {
	place, proof := presentation.CleanName(m.field("place"), 60), m.field("proof")
	if looksLikeCoordinates.MatchString(place) {
		m.say("Name the area, not its coordinates: this is public, and a base's position shouldn't be.")
		return
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	day := today
	if raw := m.field("date"); raw != "" {
		var err error
		if day, err = time.Parse("2006-01-02", raw); err != nil {
			m.say("Write the date as year-month-day, for example " + today.Format("2006-01-02") + ".")
			return
		}
	}
	if day.After(today.Add(24*time.Hour)) || day.Before(today.AddDate(0, 0, -60)) {
		m.say("The date must be within the last 60 days.")
		return
	}
	x := repository.RaidReport{ReporterUserID: m.user.ID, Location: place, RaidedOn: day, Evidence: proof}
	var err error
	if x.AttackerFactionID, x.Attacker, err = m.raidSide(ctx, m.field("attacker")); err == nil {
		x.DefenderFactionID, x.Defender, err = m.raidSide(ctx, m.field("defender"))
	}
	if err != nil {
		m.failed("save the report", err)
		return
	}
	if strings.EqualFold(x.Attacker, x.Defender) {
		m.say("The two sides must be different.")
		return
	}
	id, err := m.a.FactionHub.ReportRaid(ctx, m.scope.InstallationID, x)
	if err != nil {
		m.factionFailed("save the report", err)
		return
	}
	m.a.modulesChanged(m.scope.InstallationID, channelmodules.RaidReports)
	m.show("Thanks, your report is with staff. How did the raid end?", nil, buttonRow(
		modButton(moduleModeUpdate, "raidend", m.scope.ServerID, "The raid succeeded", discordgo.SecondaryButton, id, "SUCCESS"),
		modButton(moduleModeUpdate, "raidend", m.scope.ServerID, "It was held off", discordgo.SecondaryButton, id, "FAILED")))
}

func setRaidOutcome(ctx context.Context, m *modulePress) {
	if len(m.args) != 2 || (m.args[1] != "SUCCESS" && m.args[1] != "FAILED") {
		m.say(discord.ReplyButtonExpired)
		return
	}
	if err := m.a.FactionHub.SetRaidOutcome(ctx, m.scope.InstallationID, m.arg(0), m.user.ID, m.args[1]); err != nil {
		m.factionFailed("save the outcome", err)
		return
	}
	m.say("Saved. Staff will check your report.")
}

// proofText shows a report's proof to staff. Only a plain web link stays clickable.
func proofText(raw string) string {
	if u, err := url.Parse(strings.TrimSpace(raw)); err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && !strings.ContainsAny(raw, " \n<>") {
		return u.String()
	}
	return presentation.EscapeMarkdown(raw)
}

func reviewRaids(ctx context.Context, m *modulePress) {
	list, total, err := m.a.FactionHub.RaidReports(ctx, m.scope.InstallationID, "PENDING", 1)
	if err != nil {
		m.failed("load the reports", err)
		return
	}
	if len(list) == 0 {
		m.say("No report is waiting.")
		return
	}
	x := list[0]
	e := m.answerEmbed("💣 Raid report to review", presentation.Amber)
	e.Description = raidLine(x)
	embedField(e, "Proof from the player", proofText(x.Evidence), false)
	embedField(e, "Sent", presentation.Timestamp(x.CreatedAt, 'R'), true)
	embedField(e, "Waiting", presentation.FormatThousands(int64(total)), true)
	m.show("", e, buttonRow(modButton(moduleModeUpdate, "raidok", m.scope.ServerID, "Confirm", discordgo.SuccessButton, x.ID), modButton(moduleModeUpdate, "raidno", m.scope.ServerID, "Decline", discordgo.DangerButton, x.ID)))
}

func decideRaid(verify bool) func(context.Context, *modulePress) {
	return func(ctx context.Context, m *modulePress) {
		if _, err := m.a.FactionHub.ReviewRaid(ctx, m.scope.InstallationID, m.arg(0), verify, m.discordID()); err != nil {
			m.factionFailed("review the report", err)
			return
		}
		m.a.modulesChanged(m.scope.InstallationID, channelmodules.RaidReports, channelmodules.FactionHistory)
		text := "The report is declined and stays private."
		if verify {
			text = "The report is confirmed and on the board."
		}
		m.show(text, nil, buttonRow(modButton(moduleModePrivate, "raidnext", m.scope.ServerID, "Next report", discordgo.SecondaryButton)))
	}
}

// --- history ----------------------------------------------------------------------------------------

func historyLine(e repository.FactionEvent, mapKey string) string {
	who, other := safeLabel(e.Faction), presentation.SafeName(e.Other, 40)
	text := ""
	switch e.Kind {
	case repository.ActivityFactionCreated:
		text = "🏳️ " + who + " was founded"
		if e.Other != "" {
			text += " by " + other
		}
	case repository.HistoryDisbanded:
		text = "🕊️ " + who + " disbanded"
	case repository.ActivityLeadershipTransferred:
		text = "👑 " + other + " took over the leadership of " + who
	case repository.ActivityMemberPromoted:
		text = "⬆️ " + other + " became an officer of " + who
	case repository.ActivityMemberDemoted:
		text = "⬇️ " + other + " is a member of " + who + " again"
	case repository.ActivityMemberJoined:
		text = "➕ " + other + " joined " + who
	case repository.ActivityMemberLeft:
		text = "➖ " + other + " left " + who
	case repository.HistoryReachedFirst:
		text = "🏆 " + who + " took first place in the rankings"
	case repository.HistoryWarStarted:
		text = "⚔️ " + who + " and " + safeLabel(e.Other) + " went to war"
	case repository.HistoryWarEnded:
		text = "🏁 War between " + who + " and " + safeLabel(e.Other) + " ended " + e.Detail
	case repository.HistoryCaptured:
		text = "🚩 " + who + " took **" + presentation.SafeName(zoneName(mapKey, e.Other), 40) + "**"
		if e.Detail != "" {
			text += " from " + safeLabel(e.Detail)
		}
	case repository.HistoryRaid:
		text = "💣 " + who + " raided " + safeLabel(e.Other) + " (" + raidOutcome(e.Detail) + ")"
	default:
		text = who
	}
	return text + " • " + presentation.Timestamp(e.At, 'D')
}

const historyPage = 15

func (a *App) historyLines(ctx context.Context, sc moduleScope, factionID int64, page int) (lines []string, more bool, err error) {
	ts, err := a.Territory.Server(ctx, sc.ServerID)
	if err != nil {
		return nil, false, err
	}
	list, err := a.FactionHub.FactionTimeline(ctx, sc.InstallationID, factionID, historyPage+1, page*historyPage)
	if err != nil {
		return nil, false, err
	}
	if more = len(list) > historyPage; more {
		list = list[:historyPage]
	}
	for _, e := range list {
		lines = append(lines, historyLine(e, ts.MapKey))
	}
	return lines, more, nil
}

func (a *App) historyPanel(ctx context.Context, sc moduleScope) (discord.PanelContent, error) {
	lines, more, err := a.historyLines(ctx, sc, 0, 0)
	if err != nil {
		return discord.PanelContent{}, err
	}
	e := moduleEmbed(sc, "📜 Faction history", presentation.Neutral)
	if len(lines) == 0 {
		e.Description = "Nothing has happened yet. New factions, leadership changes, wars, territories and confirmed raids appear here."
		return discord.PanelContent{Embed: e}, nil
	}
	e.Description = joinLines(lines, 3900)
	list, err := a.allFactions(ctx, sc, false)
	if err != nil {
		return discord.PanelContent{}, err
	}
	rows := menuRow(moduleID(moduleModePrivate, "hist", sc.ServerID), "Show one faction's history", factionOptions(list))
	if more {
		rows = append(rows, buttonRow(modButton(moduleModePrivate, "hist", sc.ServerID, "Older", discordgo.SecondaryButton, 0, 1))...)
	}
	return discord.PanelContent{Embed: e, Components: rows}, nil
}

// showHistory pages the history: the ID carries a faction (0 = all) and a page.
func showHistory(ctx context.Context, m *modulePress) {
	factionID, page := m.arg(0), 0
	if len(m.args) > 1 {
		page = max(0, min(int(m.arg(1)), 200))
	}
	lines, more, err := m.a.historyLines(ctx, m.scope, factionID, page)
	if err != nil {
		m.failed("load the history", err)
		return
	}
	if len(lines) == 0 {
		m.say("Nothing is recorded here.")
		return
	}
	e := m.answerEmbed("📜 Faction history", presentation.Neutral)
	e.Description = joinLines(lines, 3900)
	newer := modButton(moduleModeUpdate, "histto", m.scope.ServerID, "Newer", discordgo.SecondaryButton, factionID, page-1)
	older := modButton(moduleModeUpdate, "histto", m.scope.ServerID, "Older", discordgo.SecondaryButton, factionID, page+1)
	newer.Disabled, older.Disabled = page == 0, !more
	m.show("", e, buttonRow(newer, older))
}
