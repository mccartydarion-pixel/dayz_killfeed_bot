package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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

// The path of every effect (docs/AUTOPILOT.md "How an action runs"):
//
//	plan -> gate -> (proposal -> approval) -> gate again -> claim by business key -> last look -> send -> outcome
//
// The claim is an INSERT on (installation, action, business key), so one logical effect is sent
// once whatever happens around it: two replicas, a retry, a restart, a manual approval racing
// the tick. An answer that never arrived leaves the effect under REVIEW, and it is looked for
// at its destination before anything is sent again.

// autopilotWork is one logical effect a planner found.
type autopilotWork struct {
	action   autopilot.Action
	ref, key string
	title    string
	summary  string
	// payload is the stable description an approver sees; its fingerprint binds the approval.
	payload any
	// expires is when a proposal for this work lapses.
	expires time.Time
	// due is false when the work may only be offered for approval ahead of its time.
	due bool
	// needsApproval forbids an unattended run whatever the settings say.
	needsApproval bool
	run           func(ctx context.Context) autopilotResult
}

// autopilotResult is what a send reported.
type autopilotResult struct {
	// sent: Yes = confirmed; No = proven not sent; Unknown = no answer.
	sent autopilot.Tri
	// permanent: not sent, and trying again cannot help until someone fixes something.
	permanent bool
	// skipped: not sent because a condition found after the claim rules this occurrence out.
	skipped bool
	// cancelled: not sent because a switch, a stop or the authorization turned against the
	// effect after the claim. Only ever set before the outside call is made.
	cancelled bool
	// held: not sent because a condition that only holds an effect back (maintenance, the
	// billing pause, an installation that is not active, a channel or an approver that does not
	// check out) was found after the claim. The effect goes back to waiting, exactly as if the
	// condition had been found a moment earlier, before the claim. code is the gate's code.
	held bool
	code string
	// lost: not sent because this process no longer holds the claim. Nothing is recorded: the
	// outcome belongs to whoever holds the claim now.
	lost   bool
	ref    string
	detail string
	// problem is set when the effect exists but did not verify against the plan.
	problem string
}

var autopilotNoMentions = &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}}

func autopilotFooter(key string) string { return autopilotMarker + " · " + key }

// autopilotCreator marks an event Autopilot created, so an uncertain creation can be found again.
func autopilotCreator(installationID int64, key string) string {
	return "autopilot:" + strconv.FormatInt(installationID, 10) + ":" + key
}

// autopilotSendOutcome reads a Discord send error. Only an explicit refusal proves the message
// was not sent; a timeout, a dropped connection or a 5xx proves nothing.
func autopilotSendOutcome(err error) (autopilot.Tri, bool, string) {
	if err == nil {
		return autopilot.Yes, false, ""
	}
	switch discord.ClassifyDeliveryError(err) {
	case discord.DeliveryConfigFault:
		return autopilot.No, true, "Discord refused: the channel is gone or the bot may not post there."
	case discord.DeliveryRejected:
		return autopilot.No, true, "Discord rejected the message."
	case discord.DeliveryRateLimited:
		return autopilot.No, false, "Discord is rate limiting; nothing was sent."
	}
	return autopilot.Unknown, false, "Discord did not answer, so it is not known whether the message arrived."
}

const (
	autopilotFindPage  = 50
	autopilotFindPages = 5
)

// autopilotFindMessage looks for Autopilot's own message for one business key in a channel,
// reading back from the newest message until it has passed since (when the effect was claimed).
// known is false when the channel could not be read, or when it is so busy that the pages read
// do not reach back to since: "not found" is then not proof that nothing was sent.
func (a *App) autopilotFindMessage(ctx context.Context, channelID, key string, since time.Time) (id string, known bool) {
	m := a.autopilotMessenger()
	if m == nil || channelID == "" {
		return "", false
	}
	want := autopilotFooter(key)
	before := ""
	for page := 0; page < autopilotFindPages; page++ {
		msgs, err := m.ChannelMessages(channelID, autopilotFindPage, before, "", "", discordgo.WithContext(ctx))
		if err != nil {
			return "", false
		}
		for _, msg := range msgs {
			if msg == nil || msg.Author == nil || !msg.Author.Bot {
				continue
			}
			for _, e := range msg.Embeds {
				if e != nil && e.Footer != nil && e.Footer.Text == want {
					return msg.ID, true
				}
			}
		}
		if len(msgs) < autopilotFindPage {
			return "", true // the whole channel was read
		}
		oldest := msgs[len(msgs)-1]
		if oldest == nil || oldest.ID == "" {
			return "", false
		}
		if !oldest.Timestamp.IsZero() && oldest.Timestamp.Before(since) {
			return "", true // read back past the claim
		}
		before = oldest.ID
	}
	return "", false
}

// autopilotReconcile looks for an effect at its destination: the channel recorded on the effect
// before it was sent. Only an effect that never got that far (the sender died right after the
// claim) is looked for where the settings point now.
func (a *App) autopilotReconcile(ctx context.Context, c autopilotContext, eff repository.AutopilotEffect) (ref string, found, known bool) {
	key := eff.BusinessKey
	if autopilot.Action(eff.Action) == autopilot.ActionRecurringEvent {
		ev, err := a.Autopilot.EventByCreator(ctx, c.t.GuildID, autopilotCreator(c.t.State.InstallationID, key))
		if err != nil {
			return "", false, false
		}
		if ev == nil {
			return "", false, true
		}
		return "event:" + strconv.FormatInt(ev.ID, 10), true, true
	}
	ch := eff.Destination
	if ch == "" {
		if autopilot.Action(eff.Action) == autopilot.ActionRaidReminder {
			var err error
			if ch, err = a.autopilotReminderChannel(ctx, c.t, c.t.State.Policy.ReminderRoute); err != nil || ch == "" {
				return "", false, false
			}
		} else {
			ch = c.t.State.Policy.PrivateChannelID
		}
	}
	id, known := a.autopilotFindMessage(ctx, ch, key, eff.ClaimedAt.Add(-time.Minute))
	return id, id != "", known
}

func (a *App) autopilotNote(ctx context.Context, c autopilotContext, kind string, action autopilot.Action, key, outcome, detail, actor, dedupe string) {
	if _, err := a.Autopilot.Record(ctx, c.t.State.InstallationID, repository.AutopilotActivity{At: c.now, Kind: kind, Action: string(action),
		BusinessKey: key, Outcome: outcome, Detail: detail, Actor: actor}, dedupe); err != nil {
		slog.Warn("component=autopilot", "event", "activity_write_failed", "err", err.Error())
	}
}

func (a *App) autopilotAudit(ctx context.Context, c autopilotContext, actor string, action autopilot.Action, key, result, detail string) {
	if a.AdminAudit == nil {
		return
	}
	inst := c.t.State.InstallationID
	if actor == "" {
		actor = "system"
	}
	after, _ := json.Marshal(map[string]string{"detail": detail})
	if err := a.AdminAudit.Record(ctx, repository.AuditEntry{OrganizationID: c.t.OrganizationID, InstallationID: &inst, ActorDiscordID: actor,
		Action: "AUTOPILOT_" + string(action), Target: key, Result: result, AfterState: after}); err != nil {
		slog.Warn("component=autopilot", "event", "audit_write_failed", "err", err.Error())
	}
}

// autopilotEvaluate runs one installation once. It is safe to call from the leader's tick and
// from a request (after an approval): every effect is claimed before it is sent.
func (a *App) autopilotEvaluate(ctx context.Context, t repository.AutopilotTarget, now time.Time) {
	ctx, cancel := context.WithTimeout(ctx, autopilotEvaluationBudget)
	defer cancel()
	a.autopilotMetrics.evaluations.Add(1)
	inst := t.State.InstallationID
	c := a.autopilotLoad(ctx, t, now)
	if !c.evidence.Observed || c.assess.Condition == autopilot.CondStaleData {
		a.autopilotMetrics.staleObservations.Add(1)
	}
	lastErr := c.policyErr
	mode, _ := autopilot.ParseMode(t.State.Mode)
	if mode == autopilot.ModeAssisted || mode == autopilot.ModeAutopilot {
		if _, err := a.Autopilot.ExpireProposals(ctx, inst, now); err != nil {
			lastErr = "storage: " + err.Error()
		}
		if _, err := a.Autopilot.StaleClaimsToReview(ctx, inst, autopilotClaimLease, now); err != nil {
			lastErr = "storage: " + err.Error()
		}
		handled := map[string]bool{}
		for _, w := range a.autopilotPlan(ctx, c) {
			handled[string(w.action)+"|"+w.key] = true
			a.autopilotConsider(ctx, c, w)
		}
		a.autopilotSweep(ctx, c, handled)
	}
	// The panel shows the state. In Observe and while paused it is edited once after the owner's
	// last change and then left alone (an edit of the existing private message; never a new post).
	a.autopilotPanelSync(ctx, c, false)
	if err := a.Autopilot.MarkEvaluated(ctx, inst, lastErr, now); err != nil {
		a.autopilotMetrics.failures.Add(1)
	}
}

// autopilotPlan lists the work that is due (or may be offered) now. It sends nothing.
func (a *App) autopilotPlan(ctx context.Context, c autopilotContext) []autopilotWork {
	if !c.policyOK {
		return nil
	}
	var out []autopilotWork
	p := c.t.State.Policy
	inst := c.t.State.InstallationID

	// Private daily briefing: one per local day, never for a day that was due before Autopilot
	// was switched on or resumed.
	if p.Briefing.Enabled && c.tzValid {
		if period, ok := autopilot.BriefingDue(p.Briefing.LocalTime, c.loc, c.now); ok && !period.DueAt.Before(c.enabledAt) {
			period := period
			key := autopilot.BriefingKey(period.Key)
			out = append(out, autopilotWork{action: autopilot.ActionDailyBriefing, key: key, due: true,
				title:   "Send the daily briefing for " + period.Key,
				summary: fmt.Sprintf("A private summary of %s for %s, posted once in <#%s>.", period.Key, c.t.ServerName, p.PrivateChannelID),
				payload: map[string]string{"day": period.Key, "channelId": p.PrivateChannelID},
				expires: period.DueAt.Add(autopilot.BriefingGrace),
				run:     func(ctx context.Context) autopilotResult { return a.autopilotSendBriefing(ctx, c, period, key) }})
		}
	}

	out = append(out, a.autopilotPlanPanel(ctx, c)...)

	// Recurring events.
	for _, rule := range p.Events {
		if !rule.Enabled {
			continue
		}
		tpl, ok := competitiveevents.TemplateByKey(rule.TemplateKey)
		if !ok {
			continue
		}
		if rule.DurationMinutes <= 0 {
			rule.DurationMinutes = tpl.DurationHours * 60
		}
		last, runs, err := a.Autopilot.EventRuleRuns(ctx, inst, rule.ID)
		if err != nil {
			a.autopilotMetrics.failures.Add(1)
			continue
		}
		d := autopilot.DecideEvent(autopilot.EventInput{Now: c.now, Rule: rule, Location: c.loc, TimezoneValid: c.tzValid, EnabledAt: c.enabledAt,
			Assessment: c.assess, Players: c.evidence.PlayersOnline, Maintenance: c.evidence.Maintenance, Events: c.events, EventsKnown: c.eventsOK,
			GuildServers: c.t.GuildServers, LastRunAt: last, Runs: runs})
		if !d.Due {
			continue
		}
		if !d.Create {
			switch d.Skip {
			case autopilot.SkipBeforeEnabled, autopilot.SkipMaxRuns:
				// These cannot change inside the window: settle the occurrence. (A cooldown can
				// lapse inside the window, so it waits like the other conditions.)
				if first, err := a.Autopilot.RecordSkipped(ctx, inst, string(autopilot.ActionRecurringEvent), d.Key, d.Reason, c.now); err == nil && first {
					a.autopilotNote(ctx, c, repository.ActivityDecision, autopilot.ActionRecurringEvent, d.Key, "SKIPPED", d.Reason, "", "")
				}
			default:
				if d.Skip == autopilot.SkipEventConflict {
					// The event in the way may be the one this occurrence started. An occurrence
					// that is already claimed or settled is not waiting for anything.
					if eff, err := a.Autopilot.Effect(ctx, inst, string(autopilot.ActionRecurringEvent), d.Key); err != nil || eff != nil {
						continue
					}
				}
				// The condition may clear before the window closes; say why once per reason.
				a.autopilotNote(ctx, c, repository.ActivityDecision, autopilot.ActionRecurringEvent, d.Key, "WAITING", d.Reason, "", "wait:"+d.Key+":"+d.Skip)
			}
			continue
		}
		rule, d := rule, d
		summary := fmt.Sprintf("%s for %d minutes with no prizes, starting when approved or due. %s",
			tpl.Name, rule.DurationMinutes, map[bool]string{true: "The existing event announcement is posted.", false: "No announcement."}[rule.Announce])
		if c.t.GuildServers > 1 {
			summary += fmt.Sprintf(" Events count kills from all %d servers in this Discord server.", c.t.GuildServers)
		}
		out = append(out, autopilotWork{action: autopilot.ActionRecurringEvent, ref: rule.ID, key: d.Key, due: true, needsApproval: !d.UnattendedOK,
			title: "Start " + tpl.Name, summary: summary,
			payload: map[string]any{"ruleId": rule.ID, "templateKey": tpl.Key, "durationMinutes": rule.DurationMinutes, "announce": rule.Announce,
				"prizes": [3]int{0, 0, 0}, "occurrence": d.Occurrence.Date, "guildServers": c.t.GuildServers},
			expires: d.Occurrence.At.Add(time.Duration(rule.WindowMinutes) * time.Minute),
			run:     func(ctx context.Context) autopilotResult { return a.autopilotCreateEvent(ctx, c, rule, tpl, d.Key) }})
	}

	// Raid window reminders.
	for _, w := range p.RaidWindows {
		if !w.Enabled || len(w.ReminderMinutes) == 0 || p.ReminderRoute == "" {
			continue
		}
		w := w
		for _, d := range autopilot.DecideReminders(w, p.QuietHours, c.loc, c.tzValid, c.evidence.Maintenance, c.enabledAt, c.now) {
			if d.Key == "" {
				continue
			}
			d := d
			work := autopilotWork{action: autopilot.ActionRaidReminder, ref: w.ID, key: d.Key, due: d.Send,
				title:   fmt.Sprintf("Remind players %d minutes before %s", d.MinutesBefore, orDefault(w.Label, "the raid window")),
				summary: fmt.Sprintf("One public notice in the events channel, with no mentions, %d minutes before the window starts. It states the schedule; it does not say raiding is on.", d.MinutesBefore),
				payload: map[string]any{"windowId": w.ID, "date": d.Window.Date, "minutesBefore": d.MinutesBefore, "route": p.ReminderRoute},
				expires: d.DueAt.Add(autopilot.ReminderGrace),
				run:     func(ctx context.Context) autopilotResult { return a.autopilotSendReminder(ctx, c, d) }}
			switch {
			case d.Send:
				out = append(out, work)
			case d.Final:
				if first, err := a.Autopilot.RecordSkipped(ctx, inst, string(autopilot.ActionRaidReminder), d.Key, d.Reason, c.now); err == nil && first {
					a.autopilotNote(ctx, c, repository.ActivityDecision, autopilot.ActionRaidReminder, d.Key, "SKIPPED", d.Reason, "", "")
				}
			case d.Skip == autopilot.RemindNotDue && d.DueAt.Sub(c.now) <= autopilotProposalTTL:
				// Offered ahead of time so an approver has more than the last minutes.
				out = append(out, work)
			case d.Skip != autopilot.RemindNotDue:
				a.autopilotNote(ctx, c, repository.ActivityDecision, autopilot.ActionRaidReminder, d.Key, "WAITING", d.Reason, "", "wait:"+d.Key+":"+d.Skip)
			}
		}
	}
	return out
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// autopilotGate authorizes one work now. The channel's privacy is asked of Discord only when
// everything else already allows the effect, and always immediately before it.
//
// prop is the approval being used, nil for work that runs by itself. An approval is only used
// while the member who gave it may still give it; when that cannot be checked nothing is claimed.
func (a *App) autopilotGate(ctx context.Context, c autopilotContext, w autopilotWork, prop *repository.AutopilotProposal, policyCurrent bool) autopilot.Decision {
	in := c.gate(w.action, w.ref, prop != nil, policyCurrent)
	if w.needsApproval {
		in.Unattended = false
	}
	if info, _ := autopilot.Info(w.action); info.Visibility == autopilot.VisibilityPrivate {
		in.DestinationPrivate = autopilot.Yes
		if d := autopilot.Authorize(in); !d.Allow {
			return d
		}
		in.DestinationPrivate, _ = a.autopilotPrivate(ctx, c.t.DiscordGuildID, c.t.State.Policy.PrivateChannelID)
	}
	if d := autopilot.Authorize(in); !d.Allow || prop == nil {
		return d
	}
	return a.autopilotApproverDecision(ctx, c.t, w.action, prop.DecidedBy)
}

// autopilotConsider takes one planned work as far as it may go now.
func (a *App) autopilotConsider(ctx context.Context, c autopilotContext, w autopilotWork) {
	inst := c.t.State.InstallationID
	eff, err := a.Autopilot.Effect(ctx, inst, string(w.action), w.key)
	if err != nil {
		a.autopilotMetrics.failures.Add(1)
		return
	}
	prop, err := a.Autopilot.ProposalByKey(ctx, inst, string(w.action), w.key)
	if err != nil {
		a.autopilotMetrics.failures.Add(1)
		return
	}
	fingerprint := autopilot.Fingerprint(inst, w.action, w.key, w.payload)
	approved := prop != nil && prop.Status == autopilot.ProposalApproved && prop.Fingerprint == fingerprint
	policyCurrent := prop == nil || prop.Status != autopilot.ProposalApproved || prop.PolicyVersion == c.t.State.Version

	if eff != nil {
		switch eff.Status {
		case repository.EffectReview:
			a.autopilotSettleReview(ctx, c, *eff, true)
		case repository.EffectRetry:
			if !w.due || eff.NextAttemptAt == nil || c.now.Before(*eff.NextAttemptAt) {
				return
			}
			viaApproval := eff.ProposalID != nil
			if viaApproval && (prop == nil || prop.ID != *eff.ProposalID || !approved || !policyCurrent) {
				// The approval covered the content and the settings of the first attempt. Either
				// has changed since, so it does not cover this one.
				const reason = "The settings changed after this was approved."
				_ = a.Autopilot.CancelRetry(ctx, inst, string(w.action), w.key, reason, c.now)
				if prop != nil {
					_ = a.Autopilot.FinishProposal(ctx, inst, prop.ID, autopilot.ProposalCancelled, reason, c.now)
				}
				a.autopilotNote(ctx, c, repository.ActivityOutcome, w.action, w.key, "CANCELLED", "Not sent. "+reason, "", "")
				return
			}
			used := prop
			if !viaApproval {
				used = nil
			}
			if d := a.autopilotGate(ctx, c, w, used, true); d.Allow {
				a.autopilotDispatch(ctx, c, w, eff.Origin, used, true, viaApproval)
			}
		}
		return // claimed, done, failed, skipped or cancelled: this effect is settled or in flight
	}

	if prop != nil && prop.Status == autopilot.ProposalApproved && (!approved || !policyCurrent) {
		_ = a.Autopilot.CloseProposal(ctx, inst, prop.ID, autopilot.ProposalCancelled, "The settings changed after this was approved.", c.now)
		a.autopilotNote(ctx, c, repository.ActivityDecision, w.action, w.key, "CANCELLED", "The settings changed after this was approved.", "", "")
		return
	}
	if !w.due && !approved {
		a.autopilotOffer(ctx, c, w, prop, fingerprint, true)
		return
	}
	if !w.due {
		return // approved ahead of time; it runs when it is due
	}
	var used *repository.AutopilotProposal
	if approved {
		used = prop
	}
	d := a.autopilotGate(ctx, c, w, used, policyCurrent)
	switch {
	case d.Allow && approved:
		a.autopilotDispatch(ctx, c, w, "APPROVED", prop, false, true)
	case d.Allow:
		a.autopilotDispatch(ctx, c, w, "AUTOPILOT", nil, false, false)
	case d.Code == autopilot.DenyNeedsApproval:
		a.autopilotOffer(ctx, c, w, prop, fingerprint, false)
	default:
		a.autopilotNote(ctx, c, repository.ActivityDecision, w.action, w.key, "BLOCKED", d.Reason, "", "deny:"+string(w.action)+":"+w.key+":"+d.Code)
	}
}

// autopilotOffer opens a proposal for a work that needs an approval. ahead is true when the
// work is not due yet: it is then offered only if an approval is what it will need.
func (a *App) autopilotOffer(ctx context.Context, c autopilotContext, w autopilotWork, prop *repository.AutopilotProposal, fingerprint string, ahead bool) {
	if prop != nil && prop.Status == autopilot.ProposalOpen {
		return
	}
	if ahead {
		in := c.gate(w.action, w.ref, false, true)
		if w.needsApproval {
			in.Unattended = false
		}
		in.DestinationPrivate, in.Maintenance = autopilot.Yes, autopilot.No
		if d := autopilot.Authorize(in); d.Code != autopilot.DenyNeedsApproval {
			return // it will run by itself, or it cannot run at all
		}
	}
	if !w.expires.After(c.now) {
		return
	}
	body, _ := json.Marshal(w.payload)
	created, err := a.Autopilot.Propose(ctx, repository.AutopilotProposal{InstallationID: c.t.State.InstallationID, Action: string(w.action), BusinessKey: w.key,
		Title: w.title, Summary: w.summary, Payload: body, Fingerprint: fingerprint, PolicyVersion: c.t.State.Version, ExpiresAt: w.expires}, c.now)
	if err != nil {
		a.autopilotMetrics.failures.Add(1)
		return
	}
	if created {
		a.autopilotNote(ctx, c, repository.ActivityDecision, w.action, w.key, "PROPOSED", w.title, "", "")
	}
}

// autopilotClaim is the claim this process holds on one effect while it runs it.
type autopilotClaim struct {
	work autopilotWork
	// attempts is the attempt number the claim was taken with. Every write and the send itself
	// name it, so a process that stalled and was replaced can neither send nor record.
	attempts int
	// prop is the approval the effect runs on; nil when it runs by itself.
	prop *repository.AutopilotProposal
}

type autopilotClaimKey struct{}

func autopilotClaimOf(ctx context.Context) *autopilotClaim {
	cl, _ := ctx.Value(autopilotClaimKey{}).(*autopilotClaim)
	return cl
}

// autopilotDispatch claims and sends one effect.
func (a *App) autopilotDispatch(ctx context.Context, c autopilotContext, w autopilotWork, origin string, prop *repository.AutopilotProposal, retry, approved bool) {
	inst := c.t.State.InstallationID
	// The claim is timed from the moment it is made, not from the start of a tick that may
	// have been evaluating other installations for a while: its lease is measured from here.
	claimedAt := c.now
	if at := a.autopilotNow(); at.After(claimedAt) {
		claimedAt = at
	}
	var claimed bool
	var err error
	if retry {
		claimed, err = a.Autopilot.ReclaimRetry(ctx, inst, string(w.action), w.key, claimedAt)
	} else {
		var proposalID *int64
		if prop != nil {
			proposalID = &prop.ID
		}
		claimed, err = a.Autopilot.ClaimEffect(ctx, inst, string(w.action), w.key, origin, proposalID, claimedAt)
	}
	if err != nil {
		a.autopilotMetrics.failures.Add(1)
		return
	}
	if !claimed {
		a.autopilotMetrics.duplicateRejected.Add(1)
		return
	}
	held, err := a.Autopilot.Effect(ctx, inst, string(w.action), w.key)
	if err != nil || held == nil || held.Status != repository.EffectClaimed {
		// The claim cannot be read back, so it cannot be named. Nothing is sent; the claim
		// lapses and is then looked for like any other whose holder went away.
		a.autopilotMetrics.failures.Add(1)
		return
	}
	cl := &autopilotClaim{work: w, attempts: held.Attempts}
	if approved {
		cl.prop = prop
	}
	if a.autopilotHooks.beforeDispatch != nil {
		a.autopilotHooks.beforeDispatch(w.action, w.key)
	}
	actor := ""
	if prop != nil {
		actor = prop.DecidedBy
	}

	// The sender reads every switch again immediately before its outside call (autopilotRecheck),
	// and a request that leaves is bound to this evaluation's deadline.
	res := w.run(context.WithValue(ctx, autopilotClaimKey{}, cl))

	// The outcome is written even when the evaluation's time ran out during the send.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), autopilotTimeout)
	defer cancel()
	if res.lost {
		a.autopilotMetrics.duplicateRejected.Add(1)
		slog.Warn("component=autopilot", "event", "claim_lost_before_send", "installation_id", inst, "action", string(w.action), "key", w.key)
		return
	}
	finish := func(status, ref, detail string, next *time.Time) bool {
		mine, err := a.Autopilot.FinishClaim(ctx, inst, string(w.action), w.key, cl.attempts, status, ref, detail, next, c.now)
		if err != nil {
			slog.Warn("component=autopilot", "event", "outcome_write_failed", "installation_id", inst, "key", w.key, "err", err.Error())
			return false
		}
		if !mine {
			// Another worker holds the effect now and will settle it by looking at the destination.
			a.autopilotMetrics.duplicateRejected.Add(1)
			slog.Warn("component=autopilot", "event", "claim_lost_before_outcome", "installation_id", inst, "action", string(w.action), "key", w.key, "outcome", status)
		}
		return mine
	}
	finishProposal := func(status, reason string) {
		if prop != nil {
			_ = a.Autopilot.FinishProposal(ctx, inst, prop.ID, status, reason, c.now)
		}
	}
	if res.held && cl.attempts == 1 {
		// Nothing had left and nothing was decided against the effect: the claim is given back,
		// and the next evaluation finds the work as it would have without this claim. An
		// approval behind it stays as it is. (A claim on a later attempt keeps its row and
		// waits like any other attempt that was proven not sent.)
		released, err := a.Autopilot.ReleaseClaim(ctx, inst, string(w.action), w.key, cl.attempts)
		if err != nil || !released {
			a.autopilotMetrics.failures.Add(1)
			return
		}
		a.autopilotNote(ctx, c, repository.ActivityDecision, w.action, w.key, "BLOCKED", res.detail, "", "deny:"+string(w.action)+":"+w.key+":"+res.code)
		return
	}
	switch {
	case res.sent == autopilot.No && res.cancelled:
		// A pause, a stop, a settings change or a lost authorization that landed after the
		// claim. Nothing had left, so "cancelled" is the fact.
		if !finish(repository.EffectCancelled, "", res.detail, nil) {
			return
		}
		finishProposal(autopilot.ProposalCancelled, res.detail)
		a.autopilotNote(ctx, c, repository.ActivityOutcome, w.action, w.key, "CANCELLED", "Not sent. "+res.detail, actor, "")
	case res.sent == autopilot.Yes && res.problem == "":
		if !finish(repository.EffectDone, res.ref, res.detail, nil) {
			return
		}
		finishProposal(autopilot.ProposalDone, "")
		a.autopilotMetrics.dispatched.Add(1)
		a.autopilotNote(ctx, c, repository.ActivityOutcome, w.action, w.key, "DONE", orDefault(res.detail, w.title), actor, "")
		a.autopilotAudit(ctx, c, actor, w.action, w.key, "success", res.ref)
	case res.sent == autopilot.Yes:
		// It happened, but not as planned. Nothing is undone automatically; staff decide.
		if !finish(repository.EffectFailed, res.ref, res.problem, nil) {
			return
		}
		finishProposal(autopilot.ProposalFailed, res.problem)
		a.autopilotMetrics.failures.Add(1)
		a.autopilotNote(ctx, c, repository.ActivityOutcome, w.action, w.key, "NEEDS_REVIEW", res.problem, actor, "")
		a.autopilotAudit(ctx, c, actor, w.action, w.key, "failure", res.problem)
	case res.sent == autopilot.No && res.skipped:
		if !finish(repository.EffectSkipped, "", res.detail, nil) {
			return
		}
		finishProposal(autopilot.ProposalCancelled, res.detail)
		a.autopilotNote(ctx, c, repository.ActivityOutcome, w.action, w.key, "SKIPPED", res.detail, actor, "")
	case res.sent == autopilot.No && res.permanent:
		if !finish(repository.EffectFailed, "", res.detail, nil) {
			return
		}
		finishProposal(autopilot.ProposalFailed, res.detail)
		a.autopilotMetrics.failures.Add(1)
		a.autopilotNote(ctx, c, repository.ActivityOutcome, w.action, w.key, "FAILED", "Not sent. "+res.detail, actor, "")
		a.autopilotAudit(ctx, c, actor, w.action, w.key, "failure", res.detail)
	case res.sent == autopilot.No:
		next := c.now.Add(2 * time.Minute)
		if !finish(repository.EffectRetry, "", res.detail, &next) {
			return
		}
		a.autopilotMetrics.failures.Add(1)
		// The store closes the effect as FAILED when this was the last attempt it allows. Say
		// that, instead of promising another try, and close the approval behind it.
		if eff, err := a.Autopilot.Effect(ctx, inst, string(w.action), w.key); err == nil && eff != nil && eff.Status == repository.EffectFailed {
			finishProposal(autopilot.ProposalFailed, res.detail)
			a.autopilotNote(ctx, c, repository.ActivityOutcome, w.action, w.key, "FAILED", fmt.Sprintf("Not sent after %d attempts. %s", eff.Attempts, res.detail), actor, "")
			a.autopilotAudit(ctx, c, actor, w.action, w.key, "failure", res.detail)
			return
		}
		a.autopilotNote(ctx, c, repository.ActivityOutcome, w.action, w.key, "RETRY", "Not sent; it will be tried again. "+res.detail, actor, "")
	default:
		// No answer. The request may have arrived: this is never recorded as cancelled or failed.
		if !finish(repository.EffectReview, "", res.detail, nil) {
			return
		}
		a.autopilotMetrics.failures.Add(1)
		a.autopilotNote(ctx, c, repository.ActivityOutcome, w.action, w.key, "UNKNOWN", res.detail+" It will be checked before anything is sent again.", actor, "")
	}
}

// autopilotRecheck reads again, after the claim and immediately before the outside call,
// everything the effect was authorized on: the installation's own row (status, Discord server,
// DayZ server), the mode, the pause, the emergency stop, the feature switch, the settings
// version, the billing pause, maintenance, the approval and - with live - what only Discord can
// say: the destination's privacy and the approver's present permission. channelID is the
// channel the request is about to go to. Anything that cannot be read denies.
//
// With live false it reads the database and this process's memory only, so it can be called
// while the event-start lock is held.
func (a *App) autopilotRecheck(ctx context.Context, c autopilotContext, cl *autopilotClaim, channelID string, live bool) autopilot.Decision {
	inst := c.t.State.InstallationID
	if cl == nil {
		return autopilot.Decision{Code: autopilot.DenyApprovalUnknown, Reason: "The effect is not claimed, so nothing was sent."}
	}
	w := cl.work
	t, err := a.Autopilot.Target(ctx, c.t.OrganizationID, inst)
	if errors.Is(err, repository.ErrAutopilotNotFound) {
		return autopilot.Decision{Code: autopilot.DenyNotOperational, Reason: "This installation is no longer there."}
	}
	if err != nil {
		return autopilot.Decision{Code: autopilot.DenyModeUnknown, Reason: "The settings could not be re-read."}
	}
	if t.GuildID != c.t.GuildID || t.DiscordGuildID != c.t.DiscordGuildID || t.ServerID != c.t.ServerID {
		return autopilot.Decision{Code: autopilot.DenyInstallationChanged, Reason: "The installation's Discord server or DayZ server changed after this was planned."}
	}
	info, _ := autopilot.Info(w.action)
	fresh := c
	fresh.t.State.Mode, fresh.t.State.Paused, fresh.t.Status = t.State.Mode, t.State.Paused, t.Status
	fresh.stop, _ = a.autopilotStop(ctx)
	flag, flagRead := a.autopilotFlagNow(ctx, inst)
	if !flagRead {
		return autopilot.Decision{Code: autopilot.DenyModeUnknown, Reason: "The feature switch could not be re-read."}
	}
	fresh.flag = flag
	fresh.servicePaused = a.autopilotServicePaused(ctx, t)
	if info.Visibility == autopilot.VisibilityPublic {
		fresh.evidence.Maintenance = a.autopilotMaintenance(ctx, t)
	}
	in := fresh.gate(w.action, w.ref, cl.prop != nil, t.State.Version == c.t.State.Version)
	if w.needsApproval {
		in.Unattended = false
	}
	in.DestinationPrivate = autopilot.Yes // asked of Discord below, when everything else allows
	if d := autopilot.Authorize(in); !d.Allow {
		return d
	}
	if cl.prop != nil {
		p, err := a.Autopilot.Proposal(ctx, inst, cl.prop.ID)
		if err != nil && !errors.Is(err, repository.ErrAutopilotNotFound) {
			return autopilot.Decision{Code: autopilot.DenyApprovalUnknown, Reason: "The approval could not be re-read, so nothing was sent."}
		}
		if err != nil || p.Status != autopilot.ProposalApproved || p.Fingerprint != cl.prop.Fingerprint || p.PolicyVersion != t.State.Version {
			return autopilot.Decision{Code: autopilot.DenyApprovalWithdrawn, Reason: "The approval is no longer in force."}
		}
	}
	if !live {
		return autopilot.Decision{Allow: true}
	}
	if info.Visibility == autopilot.VisibilityPrivate {
		if channelID == "" || channelID != c.t.State.Policy.PrivateChannelID {
			return autopilot.Decision{Code: autopilot.DenyDestinationChanged, Reason: "The destination is not the chosen private channel, so nothing was sent."}
		}
		in.DestinationPrivate, _ = a.autopilotPrivate(ctx, c.t.DiscordGuildID, channelID)
		if d := autopilot.Authorize(in); !d.Allow {
			return d
		}
	}
	if cl.prop != nil {
		return a.autopilotApproverDecision(ctx, t, w.action, cl.prop.DecidedBy)
	}
	return autopilot.Decision{Allow: true}
}

// autopilotDenied is the result of an effect the recheck refused after its claim. A switch, a
// stop, a settings change or a withdrawn approval cancels the effect for good, as a pause after
// the claim always has. A condition that would only have held the effect back had it been seen
// before the claim holds it back now too.
func autopilotDenied(d autopilot.Decision) autopilotResult {
	res := autopilotResult{sent: autopilot.No, detail: d.Reason, code: d.Code}
	switch d.Code {
	case autopilot.DenyMaintenance, autopilot.DenyMaintenanceUnkn, autopilot.DenyServicePaused, autopilot.DenyNotOperational, autopilot.DenyNoServer,
		autopilot.DenyPrivacyUnknown, autopilot.DenyNotPrivate, autopilot.DenyApprovalUnknown, autopilot.DenyApproverNotAllowed, autopilot.DenyApproverUnknown:
		res.held = true
	default:
		res.cancelled = true
	}
	return res
}

// autopilotMaintenance reads maintenance mode now. Unknown when it cannot be read.
func (a *App) autopilotMaintenance(ctx context.Context, t repository.AutopilotTarget) autopilot.Tri {
	if a.autopilotHooks.evidence != nil {
		return a.autopilotHooks.evidence(ctx, t, a.autopilotNow()).Maintenance
	}
	if t.ServerID <= 0 || a.ServerPanels == nil {
		return autopilot.Unknown
	}
	on, err := a.ServerPanels.Maintenance(ctx, t.ServerID)
	if err != nil {
		return autopilot.Unknown
	}
	return autopilot.TriOf(on)
}

// autopilotApproverDecision turns the approver check into a gate answer.
func (a *App) autopilotApproverDecision(ctx context.Context, t repository.AutopilotTarget, action autopilot.Action, discordUserID string) autopilot.Decision {
	switch state, _ := a.autopilotApprover(ctx, t, action, discordUserID); state {
	case autopilot.Yes:
		return autopilot.Decision{Allow: true}
	case autopilot.No:
		return autopilot.Decision{Code: autopilot.DenyApproverNotAllowed, Reason: "The member who approved this no longer has the permission to approve it."}
	}
	return autopilot.Decision{Code: autopilot.DenyApproverUnknown, Reason: "The approver's permission could not be checked, so nothing was sent."}
}

// autopilotApprover reports whether the member who approved an effect may still approve it:
// the same levels the approval itself asked for (autopilotDecide), from the same sources the
// website and the Discord panel read them from. Unknown when any of them cannot be read.
func (a *App) autopilotApprover(ctx context.Context, t repository.AutopilotTarget, action autopilot.Action, discordUserID string) (autopilot.Tri, string) {
	if a.autopilotHooks.approver != nil {
		return a.autopilotHooks.approver(ctx, t, action, discordUserID)
	}
	if discordUserID == "" {
		return autopilot.Unknown, "The approval does not say who gave it."
	}
	if a.ServerPanels == nil {
		return autopilot.Unknown, "Staff permissions are unavailable."
	}
	rows, err := a.ServerPanels.Servers(ctx, t.DiscordGuildID)
	if err != nil {
		return autopilot.Unknown, "Staff permissions could not be read."
	}
	owner := false
	for _, row := range rows {
		if row.InstallationID == t.State.InstallationID && row.OwnerDiscordID != "" && row.OwnerDiscordID == discordUserID {
			owner = true
		}
	}
	var mapped []string
	discordAdmin := false
	if !owner {
		roles, err := a.memberRolesCached(t.DiscordGuildID, discordUserID)
		if err != nil {
			return autopilot.Unknown, "Discord could not be asked about the approver."
		}
		if a.Permissions != nil && len(roles) > 0 {
			if mapped, err = a.Permissions.LevelsForRoles(ctx, t.State.InstallationID, roles); err != nil {
				return autopilot.Unknown, "Staff permissions could not be read."
			}
		}
		if a.Discord != nil {
			list, err := a.Discord.GuildRoleList(t.DiscordGuildID)
			if err != nil {
				return autopilot.Unknown, "Discord could not be asked about the approver's roles."
			}
			held := map[string]bool{}
			for _, id := range roles {
				held[id] = true
			}
			for _, role := range list {
				if held[role.ID] && role.Permissions&(discordgo.PermissionAdministrator|discordgo.PermissionManageServer) != 0 {
					discordAdmin = true
				}
			}
		}
	}
	level := panelLevel(owner, discordAdmin, mapped)
	if !permissions.Allows(level, permissions.CapFeatureSettingsManage) {
		return autopilot.No, ""
	}
	if (action == autopilot.ActionRecurringEvent || action == autopilot.ActionRaidReminder) && !permissions.Allows(level, permissions.CapEventsManage) {
		return autopilot.No, ""
	}
	return autopilot.Yes, ""
}

// autopilotSettleReview resolves an effect whose outcome is unknown by looking for it. stillDue
// is false when its time has passed: it is then never sent again.
func (a *App) autopilotSettleReview(ctx context.Context, c autopilotContext, eff repository.AutopilotEffect, stillDue bool) {
	inst := c.t.State.InstallationID
	action := autopilot.Action(eff.Action)
	ref, found, known := a.autopilotReconcile(ctx, c, eff)
	switch {
	case !known:
		return // stays under review; shown under "Needs you"
	case found:
		_ = a.Autopilot.ResolveReview(ctx, inst, eff.Action, eff.BusinessKey, repository.EffectDone, ref, "Found at its destination; it was sent once.", nil, c.now)
		if eff.ProposalID != nil {
			_ = a.Autopilot.FinishProposal(ctx, inst, *eff.ProposalID, autopilot.ProposalDone, "", c.now)
		}
		a.autopilotNote(ctx, c, repository.ActivityOutcome, action, eff.BusinessKey, "DONE", "Confirmed after an unanswered send: it arrived once.", "", "")
	case c.now.Sub(eff.ClaimedAt) < autopilotEvaluationBudget:
		// The request that was claimed may still be on its way: a sender has until the end of
		// its evaluation. "Not there yet" is not "not sent"; it stays under review until then.
		return
	case stillDue && eff.Attempts < repository.AutopilotMaxAttempts:
		next := c.now
		_ = a.Autopilot.ResolveReview(ctx, inst, eff.Action, eff.BusinessKey, repository.EffectRetry, "", "Confirmed not sent; trying again.", &next, c.now)
	default:
		_ = a.Autopilot.ResolveReview(ctx, inst, eff.Action, eff.BusinessKey, repository.EffectFailed, "", "Confirmed not sent, and its time has passed.", nil, c.now)
		if eff.ProposalID != nil {
			_ = a.Autopilot.FinishProposal(ctx, inst, *eff.ProposalID, autopilot.ProposalFailed, "Not sent before its time passed.", c.now)
		}
		a.autopilotNote(ctx, c, repository.ActivityOutcome, action, eff.BusinessKey, "FAILED", "Confirmed not sent, and its time has passed.", "", "")
	}
}

// autopilotSweep settles what no planner asked about this time: effects whose time passed, and
// approvals that were never used.
func (a *App) autopilotSweep(ctx context.Context, c autopilotContext, handled map[string]bool) {
	inst := c.t.State.InstallationID
	open, err := a.Autopilot.OpenEffects(ctx, inst)
	if err != nil {
		a.autopilotMetrics.failures.Add(1)
		return
	}
	for _, eff := range open {
		if handled[eff.Action+"|"+eff.BusinessKey] {
			continue
		}
		switch eff.Status {
		case repository.EffectReview:
			a.autopilotSettleReview(ctx, c, eff, false)
		case repository.EffectRetry:
			_ = a.Autopilot.EndRetry(ctx, inst, eff.Action, eff.BusinessKey, "Not sent before its time passed.", c.now)
			if eff.ProposalID != nil {
				_ = a.Autopilot.FinishProposal(ctx, inst, *eff.ProposalID, autopilot.ProposalFailed, "Not sent before its time passed.", c.now)
			}
			a.autopilotNote(ctx, c, repository.ActivityOutcome, autopilot.Action(eff.Action), eff.BusinessKey, "FAILED", "Not sent before its time passed.", "", "")
		}
	}
	unsent, err := a.Autopilot.ApprovedUnsent(ctx, inst)
	if err != nil {
		return
	}
	for _, p := range unsent {
		if !p.ExpiresAt.After(c.now) {
			_ = a.Autopilot.CloseProposal(ctx, inst, p.ID, autopilot.ProposalExpired, "Its time passed before it could run.", c.now)
			a.autopilotNote(ctx, c, repository.ActivityOutcome, autopilot.Action(p.Action), p.BusinessKey, "EXPIRED", "Approved, but its time passed before it could run.", "", "")
		}
	}
}

// --- senders ----------------------------------------------------------------------------------------------------

// autopilotSend posts one message of one claimed effect. The channel is written on the effect
// first, so that a send whose answer is lost is looked for in this channel.
func (a *App) autopilotSend(ctx context.Context, c autopilotContext, action autopilot.Action, key, channelID string, embed *discordgo.MessageEmbed, components []discordgo.MessageComponent) autopilotResult {
	m := a.autopilotMessenger()
	if m == nil {
		return autopilotResult{sent: autopilot.No, detail: "Discord is not connected."}
	}
	cl := autopilotClaimOf(ctx)
	// Everything is read again here, immediately before the request.
	if d := a.autopilotRecheck(ctx, c, cl, channelID, true); !d.Allow {
		return autopilotDenied(d)
	}
	// The last write before the request names this process's own claim. A process that stalled
	// past its lease and was replaced fails here and sends nothing.
	if err := a.Autopilot.SetClaimDestination(ctx, c.t.State.InstallationID, string(action), key, cl.attempts, channelID); err != nil {
		if errors.Is(err, repository.ErrAutopilotNotFound) {
			return autopilotResult{sent: autopilot.No, lost: true, detail: "Another worker holds this effect now; nothing was sent."}
		}
		return autopilotResult{sent: autopilot.No, detail: "The destination could not be recorded, so nothing was sent."}
	}
	if ctx.Err() != nil {
		return autopilotResult{sent: autopilot.No, detail: "There was no time left to send safely; nothing was sent."}
	}
	// The request ends with this evaluation (autopilotEvaluationBudget), well inside the claim's
	// lease (autopilotClaimLease): no request of this claim is still on its way when another
	// worker may take the effect over. A request cut off here has an unknown outcome.
	msg, err := m.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{Embeds: []*discordgo.MessageEmbed{embed}, Components: components, AllowedMentions: autopilotNoMentions},
		discordgo.WithContext(ctx))
	sent, permanent, detail := autopilotSendOutcome(err)
	res := autopilotResult{sent: sent, permanent: permanent, detail: detail}
	if msg != nil {
		res.ref = msg.ID
	}
	return res
}

const autopilotColor = 0xC8A04A

func (a *App) autopilotBriefingFacts(ctx context.Context, c autopilotContext, period autopilot.BriefingPeriod) autopilot.BriefingFacts {
	f := autopilot.BriefingFacts{ServerName: c.t.ServerName, Period: period, Timezone: c.t.Timezone}
	day, err := a.Autopilot.DaySummary(ctx, c.t.GuildID, c.t.ServerID, period.From, period.To)
	if err != nil {
		slog.Warn("component=autopilot", "event", "briefing_summary_partial", "err", err.Error())
	}
	f.ActivePlayers, f.NewPlayers, f.PeakPlayers, f.Kills, f.LongestKillM = day.Active, day.New, day.Peak, day.Kills, day.LongestKillM
	f.PlayerDays = autopilot.PlayerDaysNote(period.From, period.To)
	f.TopKiller, f.TopKillerN = day.TopKiller, day.TopKillerN
	if len(day.Factions) > 0 {
		f.FactionMetric, f.Factions = "kills", day.Factions
	}
	f.CompletedEvents, f.RewardsKnown, f.RewardCredits, f.RewardCount = day.Events, day.RewardsKnown, day.RewardCredits, day.RewardCount
	for _, i := range c.evidence.Incidents {
		f.Problems = append(f.Problems, i.Label)
	}
	for _, feed := range c.evidence.DeliveryProblems {
		f.Problems = append(f.Problems, "Discord delivery is failing for "+feed)
	}
	if c.assess.Condition != autopilot.CondHealthy && c.assess.Condition != autopilot.CondEmptyServer && c.assess.Condition != autopilot.CondQuietFeed {
		f.Problems = append(f.Problems, c.assess.Headline)
	}
	for i, u := range a.autopilotUpcoming(c) {
		if i == 3 {
			break
		}
		f.Next = append(f.Next, fmt.Sprintf("%s · <t:%d:f>", u.Title, u.At.Unix()))
	}
	return f
}

func (a *App) autopilotSendBriefing(ctx context.Context, c autopilotContext, period autopilot.BriefingPeriod, key string) autopilotResult {
	facts := a.autopilotBriefingFacts(ctx, c, period)
	embed := &discordgo.MessageEmbed{Title: autopilot.BriefingTitle(facts), Color: autopilotColor,
		Description: "Yesterday on your server, from stored records. Anything not measured says so.",
		Footer:      &discordgo.MessageEmbedFooter{Text: autopilotFooter(key)}}
	for _, s := range autopilot.BriefingSections(facts) {
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: s.Title, Value: s.Body})
	}
	res := a.autopilotSend(ctx, c, autopilot.ActionDailyBriefing, key, c.t.State.Policy.PrivateChannelID, embed, nil)
	if res.sent == autopilot.Yes {
		res.detail = "Daily briefing for " + period.Key + " sent."
	}
	return res
}

func (a *App) autopilotSendReminder(ctx context.Context, c autopilotContext, d autopilot.ReminderDecision) autopilotResult {
	channelID, err := a.autopilotReminderChannel(ctx, c.t, c.t.State.Policy.ReminderRoute)
	if err != nil {
		return autopilotResult{sent: autopilot.No, detail: "The events channel could not be looked up."}
	}
	if channelID == "" {
		// Never fall back to another channel.
		return autopilotResult{sent: autopilot.No, permanent: true, detail: "No events channel is set for this server."}
	}
	title, body := autopilot.ReminderText(c.t.ServerName, d.Window)
	res := a.autopilotSend(ctx, c, autopilot.ActionRaidReminder, d.Key, channelID, &discordgo.MessageEmbed{Title: title, Description: body, Color: autopilotColor,
		Footer: &discordgo.MessageEmbedFooter{Text: autopilotFooter(d.Key)}}, nil)
	if res.sent == autopilot.Yes {
		res.detail = fmt.Sprintf("Raid window reminder (%d minutes before) posted.", d.MinutesBefore)
	}
	return res
}

// autopilotCreateEvent creates one event through the existing event repository, with explicit
// zero prizes, and verifies what was stored. The event scheduler owns it from then on.
//
// Starting an event is serialized per Discord server (WithEventLock): two workers deciding about
// two different rules at the same instant take turns, and the second one sees the first one's
// event. Only database work happens under the lock; what Discord has to say is asked before it.
func (a *App) autopilotCreateEvent(ctx context.Context, c autopilotContext, rule autopilot.EventRule, tpl competitiveevents.Template, key string) autopilotResult {
	if a.Events == nil {
		return autopilotResult{sent: autopilot.No, detail: "The event service is unavailable."}
	}
	cl := autopilotClaimOf(ctx)
	if d := a.autopilotRecheck(ctx, c, cl, "", true); !d.Allow {
		return autopilotDenied(d)
	}
	var res autopilotResult
	started, err := a.Autopilot.WithEventLock(ctx, c.t.GuildID, autopilotEventLockWait, func(ctx context.Context) {
		res = a.autopilotCreateEventLocked(ctx, c, cl, rule, tpl, key)
	})
	if !started {
		_ = err
		return autopilotResult{sent: autopilot.No, detail: "Another event was being started for this Discord server; nothing was started."}
	}
	return res
}

// autopilotCreateEventLocked is the part of autopilotCreateEvent that runs under the event-start lock.
func (a *App) autopilotCreateEventLocked(ctx context.Context, c autopilotContext, cl *autopilotClaim, rule autopilot.EventRule, tpl competitiveevents.Template, key string) autopilotResult {
	inst := c.t.State.InstallationID
	creator := autopilotCreator(inst, key)
	start := c.now
	end := start.Add(time.Duration(rule.DurationMinutes) * time.Minute)
	plan := autopilot.EventPlan{RuleID: rule.ID, TemplateKey: tpl.Key, StartsAt: start, EndsAt: end, Announce: rule.Announce, GuildWide: true, GuildServers: c.t.GuildServers}
	verify := func(ev *repository.AutopilotEventRef) autopilotResult {
		res := autopilotResult{sent: autopilot.Yes, ref: "event:" + strconv.FormatInt(ev.ID, 10), detail: tpl.Name + " started with no prizes."}
		var s, e time.Time
		if ev.StartsAt != nil {
			s = *ev.StartsAt
		}
		if ev.EndsAt != nil {
			e = *ev.EndsAt
		}
		if err := autopilot.VerifyEventPlan(plan, ev.TemplateKey, ev.Prizes, s, e); err != nil {
			res.problem = "The event was created but does not match the plan: " + err.Error() + ". Check it in Events."
		}
		return res
	}
	// An earlier attempt may have created it without the answer arriving.
	existing, err := a.Autopilot.EventByCreator(ctx, c.t.GuildID, creator)
	if err != nil {
		return autopilotResult{sent: autopilot.No, detail: "The existing events could not be read."}
	}
	if existing != nil {
		return verify(existing)
	}
	// The plan was decided against the events read at the start of this evaluation. Another rule
	// of the same evaluation, or staff, may have started one since: read them again.
	current, known := a.autopilotEvents(ctx, c.t.GuildID)
	if !known {
		return autopilotResult{sent: autopilot.No, detail: "The existing events could not be read."}
	}
	for _, ev := range current {
		if ev.StartsAt.Before(end) && start.Before(ev.EndsAt) {
			return autopilotResult{sent: autopilot.No, skipped: true, detail: fmt.Sprintf("Not started: “%s” is already %s in that time.", ev.Name, strings.ToLower(ev.Status))}
		}
	}
	valid, err := competitiveevents.ValidatePlan(tpl.Type, tpl.Name, tpl.Description, tpl.Config, nil, end, [3]int{0, 0, 0}, start)
	if err != nil {
		return autopilotResult{sent: autopilot.No, permanent: true, detail: "The event service refused the plan: " + err.Error()}
	}
	cfg, _ := json.Marshal(valid.Config)
	startsAt, endsAt := valid.StartsAt, valid.EndsAt
	if a.autopilotHooks.beforeEventCreate != nil {
		a.autopilotHooks.beforeEventCreate(key)
	}
	// Immediately before the write: the switches again (database only, the lock is held), and
	// that this process still holds the claim.
	if d := a.autopilotRecheck(ctx, c, cl, "", false); !d.Allow {
		return autopilotDenied(d)
	}
	if mine, err := a.Autopilot.HoldsClaim(ctx, inst, string(autopilot.ActionRecurringEvent), key, cl.attempts); err != nil {
		return autopilotResult{sent: autopilot.No, detail: "The claim could not be re-read, so nothing was started."}
	} else if !mine {
		return autopilotResult{sent: autopilot.No, lost: true, detail: "Another worker holds this effect now; nothing was started."}
	}
	if _, err := a.Events.CreateOwnerEvent(ctx, c.t.GuildID, repository.CompetitiveEvent{Type: valid.Type, Name: valid.Name, Description: valid.Description,
		Status: competitiveevents.StatusActive, StartsAt: &startsAt, EndsAt: &endsAt, Config: cfg}, tpl.Key, rule.Announce, [3]int{0, 0, 0}, creator); err != nil {
		// The write may or may not have landed: look before anything else happens.
		return autopilotResult{sent: autopilot.Unknown, detail: "The event service did not confirm the event."}
	}
	stored, err := a.Autopilot.EventByCreator(ctx, c.t.GuildID, creator)
	if err != nil || stored == nil {
		return autopilotResult{sent: autopilot.Unknown, detail: "The event was written but could not be read back."}
	}
	plan.EndsAt = endsAt
	return verify(stored)
}

// autopilotResultsCardAllowed is asked by the completion publisher before it posts the results
// card of an ended event (LiveCompletionPublisher.SetEventGate). It is the same question the
// announcer asks before a start card: the results of an event Autopilot created are held while
// Autopilot may not act, and posted when it may again.
func (a *App) autopilotResultsCardAllowed(ctx context.Context, guildID, eventID int64) bool {
	return a.autopilotAnnouncementAllowed(ctx, guildID, eventID, a.autopilotNow())
}

// autopilotAnnouncementAllowed is asked by the event announcer (publishEventAnnouncements)
// before it posts a card. The card of an event Autopilot created is the rest of Autopilot's own
// effect, so it is posted only while Autopilot may act for that installation right now: the
// emergency stop, the feature switch, the mode, the pause, the installation's status, the
// billing pause and maintenance are read at this moment. A held card stays in the announcer's
// queue. An event Autopilot did not create is never held here.
func (a *App) autopilotAnnouncementAllowed(ctx context.Context, guildID, eventID int64, now time.Time) bool {
	if a.Autopilot == nil {
		return true
	}
	creator, err := a.Autopilot.EventCreator(ctx, guildID, eventID)
	if err != nil {
		return false // who made it is unknown this time; the announcer asks again on its next round
	}
	parts := strings.SplitN(creator, ":", 3)
	if len(parts) != 3 || parts[0] != "autopilot" {
		return true
	}
	inst, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return true
	}
	hold := func(code, reason string) bool {
		c := autopilotContext{now: now}
		c.t.State.InstallationID = inst
		a.autopilotNote(ctx, c, repository.ActivityDecision, autopilot.ActionRecurringEvent, parts[2], "ANNOUNCEMENT_HELD",
			"The event's announcement is held: "+reason, "", "announce-held:"+parts[2]+":"+code)
		return false
	}
	t, err := a.Autopilot.TargetByInstallation(ctx, inst)
	if err != nil || t.GuildID != guildID {
		return false
	}
	flag, flagRead := a.autopilotFlagNow(ctx, inst)
	if !flagRead {
		return false
	}
	c := autopilotContext{t: t, now: now, flag: flag, policyOK: true}
	c.stop, _ = a.autopilotStop(ctx)
	c.servicePaused = a.autopilotServicePaused(ctx, t)
	c.evidence.Maintenance = a.autopilotMaintenance(ctx, t)
	// The creation was authorized when it happened. What is asked here is only whether anything
	// stops Autopilot now, so the per-action switches are taken as given.
	in := c.gate(autopilot.ActionRecurringEvent, "", true, true)
	in.Enabled = true
	if d := autopilot.Authorize(in); !d.Allow {
		return hold(d.Code, d.Reason)
	}
	return true
}
