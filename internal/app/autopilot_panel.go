package app

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/autopilot"
	"github.com/yourname/dayz-killfeed/internal/discord"
	competitiveevents "github.com/yourname/dayz-killfeed/internal/events"
	"github.com/yourname/dayz-killfeed/internal/permissions"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// --- what is coming up ------------------------------------------------------------------------------------------

// autopilotUpcomingDTO is one line of "Next". How says what Autopilot will do at that time:
// RUNS (by itself), ASKS (offers it for approval), SHOWS (Observe: nothing is sent), HELD
// (paused or stopped), ADVISORY (staff do it) or EXISTING (another feature owns it).
type autopilotUpcomingDTO struct {
	At     time.Time `json:"at"`
	Action string    `json:"action"`
	Ref    string    `json:"ref,omitempty"`
	Title  string    `json:"title"`
	Detail string    `json:"detail"`
	How    string    `json:"how"`
}

func (c autopilotContext) how(action autopilot.Action, ref string, needsApproval bool) string {
	mode, ok := autopilot.ParseMode(c.t.State.Mode)
	switch {
	case !ok || mode == autopilot.ModeOff:
		return "OFF"
	case c.stop != autopilot.No || c.t.State.Paused || !c.flag:
		return "HELD"
	case mode == autopilot.ModeObserve:
		return "SHOWS"
	}
	if _, unattended := c.t.State.Policy.ActionEnabled(action, ref); mode == autopilot.ModeAutopilot && unattended && !needsApproval {
		return "RUNS"
	}
	return "ASKS"
}

// autopilotUpcoming lists what the settings and the existing schedules have coming. It is
// computed from the policy and stored rows; nothing is written.
func (a *App) autopilotUpcoming(c autopilotContext) []autopilotUpcomingDTO {
	out := []autopilotUpcomingDTO{}
	p := c.t.State.Policy
	if c.policyOK && c.tzValid {
		if p.Briefing.Enabled {
			if at, ok := autopilot.NextBriefing(p.Briefing.LocalTime, c.loc, c.now); ok {
				out = append(out, autopilotUpcomingDTO{At: at, Action: string(autopilot.ActionDailyBriefing), Title: "Daily briefing",
					Detail: "A private summary of the day before.", How: c.how(autopilot.ActionDailyBriefing, "", false)})
			}
		}
		for _, rule := range p.Events {
			if !rule.Enabled {
				continue
			}
			name := rule.TemplateKey
			if tpl, ok := competitiveevents.TemplateByKey(rule.TemplateKey); ok {
				name = tpl.Name
			}
			needs := c.t.GuildServers != 1 || !autopilot.UnattendedTemplate(rule.TemplateKey)
			for _, occ := range autopilot.NextOccurrences(rule.Days, rule.StartLocal, c.loc, c.now, 3) {
				out = append(out, autopilotUpcomingDTO{At: occ.At, Action: string(autopilot.ActionRecurringEvent), Ref: rule.ID, Title: name,
					Detail: fmt.Sprintf("Starts if at least %d players are online within %d minutes, with no prizes.", rule.MinPlayers, rule.WindowMinutes),
					How:    c.how(autopilot.ActionRecurringEvent, rule.ID, needs)})
			}
		}
		for _, w := range p.RaidWindows {
			if !w.Enabled {
				continue
			}
			label := orDefault(w.Label, "Raid window")
			for _, occ := range autopilot.NextWindows(w, c.loc, c.now, 2) {
				if occ.StartsAt.After(c.now) {
					out = append(out, autopilotUpcomingDTO{At: occ.StartsAt, Action: string(autopilot.ActionRaidSettings), Ref: w.ID, Title: label + " starts",
						Detail: "Staff change and confirm the raid settings; Autopilot prepares the checklist.", How: "ADVISORY"})
					if p.ReminderRoute != "" {
						for _, m := range w.ReminderMinutes {
							if at := occ.StartsAt.Add(-time.Duration(m) * time.Minute); at.After(c.now) {
								out = append(out, autopilotUpcomingDTO{At: at, Action: string(autopilot.ActionRaidReminder), Ref: w.ID,
									Title: fmt.Sprintf("Reminder: %s in %d minutes", label, m), Detail: "One public notice in the events channel, no mentions.",
									How: c.how(autopilot.ActionRaidReminder, w.ID, false)})
							}
						}
					}
				}
			}
		}
	}
	if c.evidence.NextRestartAt != nil && c.evidence.NextRestartAt.After(c.now) {
		out = append(out, autopilotUpcomingDTO{At: *c.evidence.NextRestartAt, Action: "RESTART", Title: "Server restart expected",
			Detail: "Worked out from the server's usual run length.", How: "EXISTING"})
	}
	for _, ev := range c.events {
		if ev.Status == competitiveevents.StatusScheduled && ev.StartsAt.After(c.now) {
			out = append(out, autopilotUpcomingDTO{At: ev.StartsAt, Action: "EVENT", Title: ev.Name, Detail: "Scheduled in Events.", How: "EXISTING"})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	if len(out) > 15 {
		out = out[:15]
	}
	return out
}

// --- the private control panel ----------------------------------------------------------------------------------

const autopilotPrefix = "autopilot:"

func autopilotMessageGone(err error) bool {
	var rest *discordgo.RESTError
	return errors.As(err, &rest) && rest.Message != nil && rest.Message.Code == discordgo.ErrCodeUnknownMessage
}

func (a *App) autopilotPanelView(ctx context.Context, c autopilotContext) autopilot.PanelView {
	mode, _ := autopilot.ParseMode(c.t.State.Mode)
	v := autopilot.PanelView{ServerName: c.t.ServerName, State: autopilot.EffectiveState(mode, c.t.State.Paused),
		Game: c.assess.Game.Label, Players: c.assess.Players.Label, Feed: c.assess.Feed.Label}
	for _, u := range a.autopilotUpcoming(c) {
		if u.How != "EXISTING" {
			v.Next = fmt.Sprintf("%s <t:%d:R>", u.Title, u.At.Unix())
			break
		}
	}
	if counts, err := a.Autopilot.Counts(ctx, c.t.State.InstallationID, c.now); err == nil {
		var needs []string
		if counts.OpenProposals > 0 {
			needs = append(needs, fmt.Sprintf("%d to review", counts.OpenProposals))
		}
		if counts.Review > 0 {
			needs = append(needs, fmt.Sprintf("%d to check", counts.Review))
		}
		v.NeedsYou = strings.Join(needs, ", ")
	}
	if recent, err := a.Autopilot.Activity(ctx, c.t.State.InstallationID, 20); err == nil {
		for _, r := range recent {
			// The panel's own post is not news on the panel.
			if r.Kind == repository.ActivityOutcome && r.Outcome == "DONE" && r.Action != string(autopilot.ActionControlPanel) && r.Action != string(autopilot.ActionPanelRepair) {
				v.Completed = fmt.Sprintf("%s <t:%d:R>", r.Detail, r.At.Unix())
				break
			}
		}
	}
	return v
}

func autopilotPanelMessage(installationID int64, v autopilot.PanelView, key string, now time.Time) (*discordgo.MessageEmbed, []discordgo.MessageComponent) {
	lines := append(autopilot.PanelLines(v), fmt.Sprintf("Updated <t:%d:R>", now.Unix()))
	embed := &discordgo.MessageEmbed{Title: fmt.Sprintf("CHAMPIONS® Autopilot · %s · %s", v.ServerName, autopilot.StateLabel(v.State)),
		Description: strings.Join(lines, "\n"), Color: autopilotColor, Footer: &discordgo.MessageEmbedFooter{Text: autopilotFooter(key)}}
	id := strconv.FormatInt(installationID, 10)
	row := discordgo.ActionsRow{Components: []discordgo.MessageComponent{
		discordgo.Button{Label: "Review", Style: discordgo.PrimaryButton, CustomID: autopilotPrefix + "review:" + id},
		discordgo.Button{Label: "Schedule", Style: discordgo.SecondaryButton, CustomID: autopilotPrefix + "schedule:" + id},
		discordgo.Button{Label: "History", Style: discordgo.SecondaryButton, CustomID: autopilotPrefix + "history:" + id},
	}}
	switch v.State {
	case autopilot.StatePaused:
		row.Components = append(row.Components, discordgo.Button{Label: "Resume", Style: discordgo.SecondaryButton, CustomID: autopilotPrefix + "resume:" + id})
	case string(autopilot.ModeOff):
	default:
		row.Components = append(row.Components, discordgo.Button{Label: "Pause", Style: discordgo.DangerButton, CustomID: autopilotPrefix + "pause:" + id})
	}
	return embed, []discordgo.MessageComponent{row}
}

// autopilotPlanPanel returns the post (or the repair) of the control panel when one is owed.
// There is one panel per installation; a new one is posted only when there is none, when the
// owner chose another channel, or - with the repair switch on - when Discord confirmed that
// the message no longer exists.
func (a *App) autopilotPlanPanel(ctx context.Context, c autopilotContext) []autopilotWork {
	p := c.t.State.Policy
	inst := c.t.State.InstallationID
	if !p.Panel.Enabled || p.PrivateChannelID == "" {
		return nil
	}
	panel, err := a.Autopilot.Panel(ctx, inst)
	if err != nil {
		return nil
	}
	next := panel.Generation + 1
	key := autopilot.PanelPostKey(next)
	for _, act := range []autopilot.Action{autopilot.ActionControlPanel, autopilot.ActionPanelRepair} {
		eff, err := a.Autopilot.Effect(ctx, inst, string(act), key)
		if err != nil {
			return nil
		}
		if eff == nil {
			continue
		}
		switch {
		case eff.Status == repository.EffectDone && eff.ExternalRef != "":
			// The post went out but its bookkeeping was lost: adopt it instead of posting again.
			_ = a.Autopilot.SavePanel(ctx, repository.AutopilotPanel{InstallationID: inst, ChannelID: p.PrivateChannelID, MessageID: eff.ExternalRef,
				Generation: next, Status: repository.PanelPosted}, c.now)
			return nil
		case eff.Status == repository.EffectFailed || eff.Status == repository.EffectCancelled:
			// That attempt is settled. Another may be made, at most once an hour.
			if a.autopilotThrottle.due("panel-post:"+strconv.FormatInt(inst, 10), time.Hour, c.now) {
				_ = a.Autopilot.SavePanel(ctx, repository.AutopilotPanel{InstallationID: inst, ChannelID: panel.ChannelID, MessageID: panel.MessageID,
					Generation: next, ContentHash: panel.ContentHash, Status: repository.PanelBlocked, LastError: eff.Detail, LastEditedAt: panel.LastEditedAt}, c.now)
			}
			return nil
		}
	}
	action := autopilot.ActionControlPanel
	title, summary := "Post the Autopilot control panel", fmt.Sprintf("One private message in <#%s> that Autopilot keeps up to date in place.", p.PrivateChannelID)
	switch {
	case panel.Status == repository.PanelNone, panel.ChannelID != p.PrivateChannelID, panel.Status == repository.PanelBlocked && panel.MessageID == "":
	case panel.Status == repository.PanelMissing && p.Panel.Repair:
		action, title = autopilot.ActionPanelRepair, "Restore the deleted control panel"
		summary = fmt.Sprintf("Discord confirmed the panel message is gone. One replacement is posted in <#%s>.", p.PrivateChannelID)
	default:
		return nil
	}
	return []autopilotWork{{action: action, key: key, due: true, title: title, summary: summary,
		payload: map[string]any{"channelId": p.PrivateChannelID, "generation": next}, expires: c.now.Add(7 * 24 * time.Hour),
		run: func(ctx context.Context) autopilotResult {
			v := a.autopilotPanelView(ctx, c)
			embed, components := autopilotPanelMessage(inst, v, key, c.now)
			res := a.autopilotSend(ctx, c, action, key, p.PrivateChannelID, embed, components)
			if res.sent == autopilot.Yes {
				res.detail = "Control panel posted."
				edited := c.now
				_ = a.Autopilot.SavePanel(ctx, repository.AutopilotPanel{InstallationID: inst, ChannelID: p.PrivateChannelID, MessageID: res.ref,
					Generation: next, ContentHash: autopilot.PanelHash(v), Status: repository.PanelPosted, LastEditedAt: &edited}, c.now)
				if panel.MessageID != "" && panel.ChannelID != "" && panel.ChannelID != p.PrivateChannelID && panel.Status != repository.PanelMissing {
					// The record now points at the new panel. Keep a line saying where the old one is.
					a.autopilotNote(ctx, c, repository.ActivityOutcome, autopilot.ActionControlPanel, autopilot.PanelPostKey(panel.Generation), "LEFT_IN_PLACE",
						fmt.Sprintf("The earlier control panel in <#%s> was left as it is and is no longer updated. Delete it there if it is not wanted.", panel.ChannelID),
						"", "panel-left:"+strconv.Itoa(panel.Generation))
				}
			}
			return res
		}}}
}

// autopilotPanelSync edits the existing panel in place when what it shows has changed. It never
// posts: a new message only ever comes from autopilotPlanPanel through the gate and a claim.
// An edit is idempotent, so a timeout here cannot duplicate anything. force skips the minimum
// interval (the owner just changed the state).
func (a *App) autopilotPanelSync(ctx context.Context, c autopilotContext, force bool) {
	p := c.t.State.Policy
	inst := c.t.State.InstallationID
	if a.Autopilot == nil || !c.policyOK || !p.Panel.Enabled || !c.flag || c.stop != autopilot.No {
		return // the emergency stop holds every Discord call, this one included
	}
	if c.servicePaused {
		return // service is paused for billing: nothing is sent or changed for this server
	}
	mode, ok := autopilot.ParseMode(c.t.State.Mode)
	if !ok || (mode == autopilot.ModeOff && !force) {
		return
	}
	panel, err := a.Autopilot.Panel(ctx, inst)
	if err != nil || panel.MessageID == "" || panel.ChannelID != p.PrivateChannelID || panel.Status == repository.PanelMissing || panel.Status == repository.PanelNone {
		return
	}
	// Observe and Paused change nothing in Discord, with one exception: the panel is edited once
	// after the owner's last change, so it does not go on showing a state that has ended.
	if quiet := mode == autopilot.ModeObserve || c.t.State.Paused; quiet && !force && panel.LastEditedAt != nil && !panel.LastEditedAt.Before(c.t.State.UpdatedAt) {
		return
	}
	if panel.Status != repository.PanelPosted && !force && !a.autopilotThrottle.due("panel-edit:"+strconv.FormatInt(inst, 10), 10*time.Minute, c.now) {
		return
	}
	v := a.autopilotPanelView(ctx, c)
	hash := autopilot.PanelHash(v)
	if panel.Status == repository.PanelPosted && hash == panel.ContentHash {
		return
	}
	if !force && panel.LastEditedAt != nil && c.now.Sub(*panel.LastEditedAt) < 2*time.Minute {
		return
	}
	m := a.autopilotMessenger()
	if m == nil {
		return
	}
	save := func(status, lastErr string, edited bool) {
		panel.Status, panel.LastError = status, lastErr
		if edited {
			at := c.now
			panel.ContentHash, panel.LastEditedAt = hash, &at
		}
		_ = a.Autopilot.SavePanel(ctx, panel, c.now)
	}
	// Privacy is asked again before every edit: a channel opened to members stops the panel.
	switch private, why := a.autopilotPrivate(ctx, c.t.DiscordGuildID, panel.ChannelID); private {
	case autopilot.No:
		save(repository.PanelBlocked, why, false)
		return
	case autopilot.Unknown:
		save(repository.PanelUnknown, why, false)
		return
	}
	// Immediately before the edit, what allowed it is read again. An edit that is held here is
	// simply not made; the next evaluation decides again from what it then reads.
	if why := a.autopilotPanelEditHeld(ctx, c, panel); why != "" {
		return
	}
	embed, components := autopilotPanelMessage(inst, v, autopilot.PanelPostKey(panel.Generation), c.now)
	embeds := []*discordgo.MessageEmbed{embed}
	_, err = m.ChannelMessageEditComplex(&discordgo.MessageEdit{ID: panel.MessageID, Channel: panel.ChannelID, Embeds: &embeds, Components: &components, AllowedMentions: autopilotNoMentions},
		discordgo.WithContext(ctx))
	switch {
	case err == nil:
		save(repository.PanelPosted, "", true)
	case autopilotMessageGone(err):
		// Only Discord's "unknown message" proves the panel was deleted.
		save(repository.PanelMissing, "The panel message was deleted in Discord.", false)
		a.autopilotNote(ctx, c, repository.ActivityOutcome, autopilot.ActionControlPanel, autopilot.PanelPostKey(panel.Generation), "MISSING",
			"The control panel message was deleted in Discord.", "", "panel-missing:"+strconv.Itoa(panel.Generation))
	case discord.ClassifyDeliveryError(err) == discord.DeliveryConfigFault:
		save(repository.PanelBlocked, "Discord refused the edit: the bot may not see or post in the channel.", false)
	default:
		// A timeout or a rate limit says nothing about the message. Try again later.
	}
}

// autopilotPanelEditHeld reads again what an edit of the control panel rests on and returns why
// the edit must not be made now, or "". The edit is the one Discord call Observe and Paused
// make, so it is held by the emergency stop, the feature switch, the billing pause, an
// installation that is not active or was moved, a state the owner changed since the content
// was worked out, and a panel record that no longer names this message.
func (a *App) autopilotPanelEditHeld(ctx context.Context, c autopilotContext, panel repository.AutopilotPanel) string {
	inst := c.t.State.InstallationID
	if stop, _ := a.autopilotStop(ctx); stop != autopilot.No {
		return "emergency stop"
	}
	if flag, ok := a.autopilotFlagNow(ctx, inst); !ok {
		return "feature switch unreadable"
	} else if !flag {
		return "feature off"
	}
	t, err := a.Autopilot.Target(ctx, c.t.OrganizationID, inst)
	if err != nil {
		return "installation unreadable"
	}
	if t.Status != repository.InstallationReady && t.Status != repository.InstallationDegraded {
		return "installation not active"
	}
	if t.GuildID != c.t.GuildID || t.DiscordGuildID != c.t.DiscordGuildID {
		return "installation moved"
	}
	if t.State.Mode != c.t.State.Mode || t.State.Paused != c.t.State.Paused || t.State.Version != c.t.State.Version {
		return "state changed"
	}
	if a.autopilotServicePaused(ctx, t) {
		return "service paused"
	}
	now, err := a.Autopilot.Panel(ctx, inst)
	if err != nil || now.MessageID != panel.MessageID || now.ChannelID != panel.ChannelID || now.Generation != panel.Generation ||
		now.ChannelID != t.State.Policy.PrivateChannelID {
		return "panel record changed"
	}
	return ""
}

// --- Discord buttons --------------------------------------------------------------------------------------------

// handleAutopilotComponent answers the control panel's buttons. Every press is checked again:
// the installation must belong to this Discord server, Autopilot must be available for it, and
// the member needs the same staff level the website asks for.
func (a *App) handleAutopilotComponent(s *discordgo.Session, i *discordgo.InteractionCreate) {
	say := func(text string, components ...discordgo.MessageComponent) {
		if len([]rune(text)) > 1900 {
			text = string([]rune(text)[:1899]) + "…"
		}
		discord.RespondPrivate(s, i, &discordgo.InteractionResponseData{Content: text, Components: components, AllowedMentions: autopilotNoMentions})
	}
	if i == nil || i.Type != discordgo.InteractionMessageComponent || i.Member == nil || i.Member.User == nil || i.GuildID == "" || a.Autopilot == nil || a.ServerPanels == nil {
		say("Use this from the server's Autopilot panel.")
		return
	}
	parts := strings.Split(strings.TrimPrefix(i.MessageComponentData().CustomID, autopilotPrefix), ":")
	if len(parts) < 2 {
		say("That button is no longer valid.")
		return
	}
	verb := parts[0]
	inst, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || inst <= 0 {
		say("That button is no longer valid.")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*autopilotTimeout)
	defer cancel()
	rows, err := a.ServerPanels.Servers(ctx, i.GuildID)
	if err != nil {
		say("CHAMPIONS could not check this server right now. Try again in a moment.")
		return
	}
	var row *repository.PanelServer
	for k := range rows {
		if rows[k].InstallationID == inst {
			row = &rows[k]
		}
	}
	if row == nil {
		say("That panel does not belong to this Discord server.")
		return
	}
	var mapped []string
	if a.Permissions != nil && len(i.Member.Roles) > 0 {
		if mapped, err = a.Permissions.LevelsForRoles(ctx, inst, i.Member.Roles); err != nil {
			say("CHAMPIONS could not check your permissions right now. Nothing was changed.")
			return
		}
	}
	user := i.Member.User.ID
	level := panelLevel(row.OwnerDiscordID != "" && row.OwnerDiscordID == user,
		i.Member.Permissions&(discordgo.PermissionAdministrator|discordgo.PermissionManageServer) != 0, mapped)
	if !permissions.Allows(level, permissions.CapFeatureSettingsView) {
		say("You need the Moderator level or higher in CHAMPIONS to use Autopilot.")
		return
	}
	t, err := a.Autopilot.Target(ctx, row.OrganizationID, inst)
	if err != nil {
		say("CHAMPIONS could not load Autopilot right now.")
		return
	}
	if !a.autopilotFlag(inst) {
		say("Autopilot is not available for this server.")
		return
	}
	now := a.autopilotNow()
	c := a.autopilotLoad(ctx, t, now)

	switch verb {
	case "review":
		open, err := a.Autopilot.Proposals(ctx, inst, true, 3)
		if err != nil {
			say("CHAMPIONS could not load the proposals right now.")
			return
		}
		if len(open) == 0 {
			say("Nothing is waiting for your review.")
			return
		}
		var text []string
		var comps []discordgo.MessageComponent
		for n, p := range open {
			text = append(text, fmt.Sprintf("**%d. %s**\n%s\nExpires <t:%d:R>.", n+1, p.Title, p.Summary, p.ExpiresAt.Unix()))
			ref := fmt.Sprintf("%d:%d:%s", inst, p.ID, p.Fingerprint)
			comps = append(comps, discordgo.ActionsRow{Components: []discordgo.MessageComponent{
				discordgo.Button{Label: fmt.Sprintf("Approve %d", n+1), Style: discordgo.SuccessButton, CustomID: autopilotPrefix + "approve:" + ref},
				discordgo.Button{Label: fmt.Sprintf("Reject %d", n+1), Style: discordgo.SecondaryButton, CustomID: autopilotPrefix + "reject:" + ref},
			}})
		}
		say(strings.Join(text, "\n\n"), comps...)
	case "schedule":
		up := a.autopilotUpcoming(c)
		if len(up) == 0 {
			say("Nothing is scheduled.")
			return
		}
		how := map[string]string{"RUNS": "runs by itself", "ASKS": "asks you first", "SHOWS": "shown only", "HELD": "held", "ADVISORY": "staff action", "EXISTING": "existing schedule", "OFF": "off"}
		var text []string
		for n, u := range up {
			if n == 10 {
				break
			}
			text = append(text, fmt.Sprintf("<t:%d:f> · %s · %s", u.At.Unix(), u.Title, how[u.How]))
		}
		say(strings.Join(text, "\n"))
	case "history":
		recent, err := a.Autopilot.Activity(ctx, inst, 10)
		if err != nil || len(recent) == 0 {
			say("No activity yet.")
			return
		}
		var text []string
		for _, r := range recent {
			text = append(text, fmt.Sprintf("<t:%d:f> · %s · %s", r.At.Unix(), strings.ToLower(r.Outcome), r.Detail))
		}
		say(strings.Join(text, "\n"))
	case "pause":
		// Pausing is the safe direction, so the viewing level is enough.
		if _, err := a.autopilotSetPaused(ctx, t, true, user, now); err != nil {
			say("Autopilot could not be paused: " + err.Error())
			return
		}
		say("Autopilot is paused. Nothing new will run. Your existing automations are not affected.")
	case "resume":
		if !permissions.Allows(level, permissions.CapFeatureSettingsManage) {
			say("Resuming needs the Administrator level in CHAMPIONS.")
			return
		}
		if _, err := a.autopilotSetPaused(ctx, t, false, user, now); err != nil {
			say("Autopilot could not be resumed: " + err.Error())
			return
		}
		say("Autopilot resumed. Anything that was due while it was paused is not run now.")
	case "approve", "reject":
		if len(parts) < 4 {
			say("That button is no longer valid.")
			return
		}
		proposalID, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			say("That button is no longer valid.")
			return
		}
		_, d, err := a.autopilotDecide(ctx, t, level, user, proposalID, verb == "approve", parts[3], "", now)
		switch {
		case err != nil:
			say("CHAMPIONS could not record that right now. Nothing was done.")
		case !d.Allow:
			say(d.Reason)
		case verb == "approve":
			say("Approved. The result appears under History.")
		default:
			say("Rejected. Nothing was done.")
		}
	default:
		say("That button is no longer valid.")
	}
}
