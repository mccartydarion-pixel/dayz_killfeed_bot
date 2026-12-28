package app

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/featureflags"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/presentation"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Account-linking enforcement (docs/LINK_ENFORCEMENT.md): a player who has not linked their account
// after the server's grace period of gameplay gets a temporary ban.
//
// DayZ and Nitrado have no timed ban, only a list of names. A temporary ban is therefore two list
// changes, and the second one must happen whatever goes wrong in between:
//   - the decision is stored before Nitrado is asked for anything;
//   - a change counts only after the list was read back;
//   - lifting a ban never depends on a switch, a mode or the time counting, and is retried forever.

const (
	linkEnforceEvery     = 30 * time.Second
	linkEnforcePerServer = 5         // new bans per server and pass: each costs up to three Nitrado calls
	linkEnforceGiveUp    = time.Hour // a ban that could not be placed by then is called off
	linkEnforceAlertAt   = 3         // failed tries before staff are told
)

type linkBanList interface {
	Banlist(ctx context.Context, serviceID string) ([]string, error)
	BanlistAdd(ctx context.Context, serviceID, identifier string) error
	BanlistRemove(ctx context.Context, serviceID, identifier string) error
}

type linkEnforcement struct {
	a     *App
	store *repository.LinkEnforcementRepository
	now   func() time.Time
	lists func(ctx context.Context, serverID int64) (linkBanList, string, error)
	send  func(ctx context.Context, guildID, serverID int64, msg *discordgo.MessageSend) bool
	on    sync.Map // server id -> true while its mode is not OFF: whose time is counted
}

// startLinkEnforcement starts counting (in every process: each counts for the servers it reads) and
// the ban worker (in the leader only).
func (a *App) startLinkEnforcement(ctx context.Context) {
	if a.DB == nil || a.DB.Pool == nil {
		return
	}
	l := &linkEnforcement{a: a, store: repository.NewLinkEnforcementRepository(a.DB.Pool), now: time.Now, lists: a.linkBanListFor, send: a.sendLinkEnforcementNotice}
	a.LinkEnforcement = l
	l.refresh(ctx)
	go every(ctx, linkEnforceEvery, l.refresh)
	go a.singleton(ctx, "link_enforcement", func(ctx context.Context) { every(ctx, linkEnforceEvery, l.tick) })
}

func every(ctx context.Context, d time.Duration, fn func(context.Context)) {
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			fn(ctx)
		}
	}
}

func (a *App) linkBanListFor(ctx context.Context, serverID int64) (linkBanList, string, error) {
	row, err := a.Servers.GetByID(ctx, serverID)
	if err != nil {
		return nil, "", err
	}
	client, err := a.nitradoClientForServer(ctx, *row)
	return client, row.ProviderServiceID, err
}

func (l *linkEnforcement) allowed(installationID int64) bool {
	return l.a.FeatureFlags.Enabled(installationID, featureflags.LinkEnforcement, false)
}

func (l *linkEnforcement) refresh(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	running, err := l.store.Running(ctx)
	if err != nil {
		slog.Warn("component=link_enforcement", "event", "settings_read_failed", "err", err.Error())
		return
	}
	now := map[int64]bool{}
	for _, s := range running {
		if l.allowed(s.InstallationID) {
			now[s.ServerID] = true
			l.on.Store(s.ServerID, true)
		}
	}
	l.on.Range(func(k, _ any) bool {
		if !now[k.(int64)] {
			l.on.Delete(k)
		}
		return true
	})
}

// linkTimeRecorder counts gameplay time for one server from what its log proves.
type linkTimeRecorder struct {
	a                 *App
	guildID, serverID int64
}

func (r linkTimeRecorder) ObservePresence(s killfeed.PresenceSighting) {
	l := r.a.LinkEnforcement
	if l == nil {
		return
	}
	if _, on := l.on.Load(r.serverID); !on {
		return
	}
	// This runs on the log pipeline: bounded, and a failure only means less time is counted.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var err error
	if s.Kind == killfeed.SightingListed {
		err = l.store.RecordList(ctx, r.guildID, r.serverID, s.PlayerIDs, s.At)
	} else {
		err = l.store.Record(ctx, r.guildID, r.serverID, s.PlayerIDs, s.At, s.Kind == killfeed.SightingJoined, s.Kind == killfeed.SightingLeft)
	}
	if err != nil {
		slog.Warn("component=link_enforcement", "event", "time_not_counted", "server_id", r.serverID, "err", err.Error())
	}
}

// tick is one pass of the worker.
func (l *linkEnforcement) tick(ctx context.Context) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("component=link_enforcement", "msg", "panic recovered", "panic", fmt.Sprint(p))
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	// Lifting comes first and last: first so nothing below can hold it up, last so a player who
	// linked while their ban was being placed gets it lifted in the same pass.
	l.lift(ctx)
	l.decide(ctx)
	l.place(ctx)
	l.lift(ctx)
	l.follow(ctx)
}

func warnLink(event string, err error) {
	if err != nil {
		slog.Warn("component=link_enforcement", "event", event, "err", err.Error())
	}
}

func (l *linkEnforcement) decide(ctx context.Context) {
	warnLink("relink_grace_failed", l.store.GrantRelinkGrace(ctx))
	running, err := l.store.Running(ctx)
	warnLink("settings_read_failed", err)
	for _, s := range running {
		if !l.allowed(s.InstallationID) {
			continue
		}
		server, err := l.a.Servers.GetByID(ctx, s.ServerID)
		if err != nil {
			warnLink("server_read_failed", err)
			continue
		}
		bans, err := l.store.Decide(ctx, server.GuildID, s, l.now(), linkEnforcePerServer)
		warnLink("decide_failed", err)
		for _, b := range bans {
			slog.Info("component=link_enforcement", "event", "decided", "server_id", b.ServerID, "player_id", b.PlayerID, "ban_id", b.ID, "status", b.Status, "counted_seconds", b.CountedSeconds)
			if b.Status != repository.LinkBanPending {
				l.notice(ctx, b, s.NotifyBans || b.Status == repository.LinkBanSkipped)
			}
		}
		names, err := l.store.ReviewsWaiting(ctx, s.ServerID, l.now())
		warnLink("reviews_failed", err)
		if len(names) > 0 {
			l.post(ctx, server.GuildID, s.ServerID, "🔗 Link requests are waiting for you", presentation.Amber,
				"These players are past their gameplay time, but their link request has been open for more than a day. They are not banned while it is open: approve or decline it.\n\n"+safeNames(names))
		}
	}
}

func safeNames(names []string) string {
	out := make([]string, 0, len(names))
	for i, n := range names {
		if i == 20 {
			out = append(out, fmt.Sprintf("and %d more", len(names)-20))
			break
		}
		out = append(out, presentation.SafeName(n, 40))
	}
	return strings.Join(out, "\n")
}

func nameOn(list []string, name string) bool { return priorityIndex(list, name) >= 0 }

// place puts pending bans on the server's list.
func (l *linkEnforcement) place(ctx context.Context) {
	bans, err := l.store.Pending(ctx, l.now())
	warnLink("pending_read_failed", err)
	down := map[int64]bool{} // Nitrado failed for this server in this pass: leave it alone until the next
	for _, b := range bans {
		if down[b.ServerID] || ctx.Err() != nil {
			continue
		}
		if err := l.placeOne(ctx, b); err != nil {
			down[b.ServerID] = true
			l.failed(ctx, b, err, false)
		}
	}
}

func (l *linkEnforcement) placeOne(ctx context.Context, b repository.LinkBan) error {
	finish := func(status, outcome string, unwritten bool) error {
		closed, err := l.store.Finish(ctx, b.ID, status, outcome, unwritten, l.now())
		if closed && (status == repository.LinkBanSkipped || status == repository.LinkBanFailed) {
			b.Status, b.Outcome = status, outcome
			l.notice(ctx, b, true)
		}
		return err
	}
	late := l.now().Sub(b.CreatedAt) > linkEnforceGiveUp
	if late && b.WriteStartedAt == nil {
		return finish(repository.LinkBanFailed, "NITRADO", true)
	}
	list, service, err := l.lists(ctx, b.ServerID)
	if err != nil {
		return err
	}
	names, err := list.Banlist(ctx, service)
	if err != nil {
		return err
	}
	if b.WriteStartedAt == nil && nameOn(names, b.PlayerName) {
		// Somebody else banned them. Not ours to time, and not ours to lift.
		return finish(repository.LinkBanSkipped, "ALREADY_BANNED", true)
	}
	why := "SWITCHED_OFF"
	if l.allowed(b.InstallationID) {
		if why, err = l.store.MayWrite(ctx, b, l.now()); err != nil {
			return err
		}
	}
	status := repository.LinkBanCancelled
	if why == "" && late {
		status, why = repository.LinkBanFailed, "NITRADO"
	}
	switch {
	case why == "GONE":
		return nil
	case why != "" && b.WriteStartedAt == nil:
		return finish(status, why, true)
	case why != "":
		// An earlier try may have reached the list although it failed for us.
		if err := l.takeOff(ctx, list, service, b); err != nil {
			return err
		}
		return finish(status, why, false)
	}
	if !nameOn(names, b.PlayerName) {
		if err := list.BanlistAdd(ctx, service, b.PlayerName); err != nil {
			return err
		}
		if names, err = list.Banlist(ctx, service); err != nil {
			return err
		}
		if !nameOn(names, b.PlayerName) {
			return fmt.Errorf("the name is not on the list after the change")
		}
	}
	applied, err := l.store.Applied(ctx, b.ID, l.now())
	if err != nil || applied == nil {
		return err
	}
	slog.Info("component=link_enforcement", "event", "ban_placed", "server_id", b.ServerID, "ban_id", b.ID)
	l.notice(ctx, *applied, l.wants(ctx, b.ServerID, true))
	return nil
}

func (l *linkEnforcement) wants(ctx context.Context, serverID int64, ban bool) bool {
	s, err := l.store.Settings(ctx, serverID)
	return err != nil || s == nil || ban && s.NotifyBans || !ban && s.NotifyLifts
}

// takeOff removes the name and makes sure it is gone, unless staff banned the player themselves.
func (l *linkEnforcement) takeOff(ctx context.Context, list linkBanList, service string, b repository.LinkBan) error {
	staff, err := l.store.StaffBanned(ctx, b.InstallationID, b.PlayerName)
	if err != nil || staff {
		return err
	}
	if err := list.BanlistRemove(ctx, service, b.PlayerName); err != nil {
		return err
	}
	names, err := list.Banlist(ctx, service)
	if err != nil {
		return err
	}
	if nameOn(names, b.PlayerName) {
		return fmt.Errorf("the name is still on the list after the change")
	}
	return nil
}

// lift ends every ban that is over.
func (l *linkEnforcement) lift(ctx context.Context) {
	bans, err := l.store.ToLift(ctx, l.now())
	warnLink("lift_read_failed", err)
	seen := map[int64]bool{}
	for _, b := range bans {
		seen[b.ID] = true
	}
	active, err := l.store.ActiveBans(ctx, l.now())
	warnLink("lift_read_failed", err)
	for _, b := range active {
		if !seen[b.ID] && !l.allowed(b.InstallationID) {
			bans = append(bans, b)
		}
	}
	down := map[int64]bool{}
	for _, b := range bans {
		if down[b.ServerID] || ctx.Err() != nil {
			continue
		}
		if err := l.liftOne(ctx, b); err != nil {
			down[b.ServerID] = true
			l.failed(ctx, b, err, true)
		}
	}
}

func (l *linkEnforcement) liftOne(ctx context.Context, b repository.LinkBan) error {
	why, err := l.store.LiftReason(ctx, b.ID, l.now())
	if err != nil {
		return err
	}
	staff, err := l.store.StaffBanned(ctx, b.InstallationID, b.PlayerName)
	if err != nil {
		return err
	}
	if staff {
		why = "KEPT_FOR_STAFF"
	} else {
		list, service, err := l.lists(ctx, b.ServerID)
		if err != nil {
			return err
		}
		if err := l.takeOff(ctx, list, service, b); err != nil {
			return err
		}
	}
	closed, err := l.store.Finish(ctx, b.ID, repository.LinkBanEnded, why, false, l.now())
	if err != nil || !closed {
		return err
	}
	slog.Info("component=link_enforcement", "event", "ban_lifted", "server_id", b.ServerID, "ban_id", b.ID, "why", why)
	b.Status, b.Outcome = repository.LinkBanEnded, why
	l.notice(ctx, b, l.wants(ctx, b.ServerID, false))
	return nil
}

// follow looks after bans that did not go as they should.
func (l *linkEnforcement) follow(ctx context.Context) {
	playing, err := l.store.NewlyStillPlaying(ctx)
	warnLink("still_playing_failed", err)
	for _, b := range playing {
		l.post(ctx, b.GuildID, b.ServerID, "⚠️ A banned player is still playing", presentation.Amber,
			fmt.Sprintf("**%s** is on Nitrado's ban list, but the game log still shows them on the server. The game server has not acted on the ban. It ends as planned <t:%d:R>.", presentation.SafeName(b.PlayerName, 40), b.ExpiresAt.Unix()))
	}
	lost, err := l.store.LostStaffBans(ctx, l.now())
	warnLink("staff_bans_failed", err)
	for _, b := range lost {
		list, service, err := l.lists(ctx, b.ServerID)
		if err == nil {
			err = list.BanlistAdd(ctx, service, b.PlayerName)
		}
		if err == nil {
			err = l.store.MarkKept(ctx, b.ID)
		}
		warnLink("staff_ban_not_restored", err)
	}
}

func linkRetryDelay(attempts int) time.Duration {
	if attempts >= 4 {
		return 5 * time.Minute
	}
	return time.Duration(1<<max(attempts, 0)) * 30 * time.Second
}

func (l *linkEnforcement) failed(ctx context.Context, b repository.LinkBan, cause error, lifting bool) {
	slog.Warn("component=link_enforcement", "event", "nitrado_failed", "server_id", b.ServerID, "ban_id", b.ID, "lifting", lifting, "err", cause.Error())
	n, err := l.store.Retry(context.WithoutCancel(ctx), b.ID, l.now().Add(linkRetryDelay(b.Attempts)))
	warnLink("retry_not_stored", err)
	if err != nil || n != linkEnforceAlertAt {
		return
	}
	name := presentation.SafeName(b.PlayerName, 40)
	if lifting {
		l.post(ctx, b.GuildID, b.ServerID, "🚨 A ban could not be lifted yet", presentation.Red,
			"**"+name+"** should be able to join again, but Nitrado did not confirm the change. Champion keeps trying. To end it now, take the name off the ban list in Nitrado.")
		return
	}
	l.post(ctx, b.GuildID, b.ServerID, "⚠️ A ban could not be placed yet", presentation.Amber,
		"**"+name+"** has not linked their account in time, but Nitrado did not confirm the ban. They are **not** known to be banned. Champion tries again for up to an hour.")
}

var linkOutcomeText = map[string]string{
	"EXPIRED":        "The ban time is over.",
	"LINKED":         "They linked their account.",
	"BY_STAFF":       "Lifted by staff.",
	"EXEMPT":         "Staff made them exempt.",
	"SWITCHED_OFF":   "Enforcement was switched off.",
	"KEPT_FOR_STAFF": "Staff banned this player too, so the name **stays** on the ban list.",
	"ALREADY_BANNED": "The name was already on the ban list. That ban was left as it is.",
	"NAME_UNCLEAR":   "More than one player on this server has this name, so a ban could hit the wrong one.",
	"NITRADO":        "Nitrado did not confirm the ban within an hour. The player is not banned.",
}

// notice tells staff what was done, in the words of what was confirmed.
func (l *linkEnforcement) notice(ctx context.Context, b repository.LinkBan, wanted bool) {
	if !wanted {
		return
	}
	title, color, result := "", presentation.Amber, linkOutcomeText[b.Outcome]
	switch b.Status {
	case repository.LinkBanWatched:
		title, result = "👁️ Watch only: this player would have been banned", "Nothing was changed on the server."
	case repository.LinkBanActive:
		title, color, result = "⛔ Temporary ban: account not linked", presentation.Red, "The name is on Nitrado's ban list, checked by reading the list back."
	case repository.LinkBanEnded:
		title, color = "✅ Temporary ban ended", presentation.Green
		if b.Outcome != "KEPT_FOR_STAFF" {
			result += " The name is off Nitrado's ban list, checked by reading the list back."
		}
	case repository.LinkBanSkipped:
		title = "⚠️ No ban placed: check this player"
	case repository.LinkBanFailed:
		title, color = "🚨 The ban failed", presentation.Red
	default:
		return
	}
	linked := "Not linked"
	if b.Outcome == "LINKED" {
		linked = "Linked"
	}
	e := &discordgo.MessageEmbed{Title: title, Color: color, Description: result}
	embedField(e, "Player", presentation.SafeName(b.PlayerName, 40), true)
	embedField(e, "Account", linked, true)
	embedField(e, "Gameplay time", fmt.Sprintf("%d min", b.CountedSeconds/60), true)
	embedField(e, "Ban length", fmt.Sprintf("%d min", b.BanMinutes), true)
	if b.Status == repository.LinkBanActive && b.ExpiresAt != nil {
		embedField(e, "Ends", fmt.Sprintf("<t:%d:t> (<t:%d:R>)", b.ExpiresAt.Unix(), b.ExpiresAt.Unix()), true)
	}
	if b.Manual && b.Actor != "" {
		embedField(e, "Started by", "<@"+b.Actor+">", true)
	}
	if b.Reason != "" {
		embedField(e, "Reason", presentation.SafeName(b.Reason, 300), false)
	}
	l.sendEmbed(ctx, b.GuildID, b.ServerID, e)
}

func (l *linkEnforcement) post(ctx context.Context, guildID, serverID int64, title string, color int, text string) {
	l.sendEmbed(ctx, guildID, serverID, &discordgo.MessageEmbed{Title: title, Color: color, Description: text})
}

func (l *linkEnforcement) sendEmbed(ctx context.Context, guildID, serverID int64, e *discordgo.MessageEmbed) {
	server := ""
	if name := l.a.serverNameFunc(); name != nil {
		server = name(serverID)
	}
	if server == "" {
		server = fmt.Sprintf("Server %d", serverID)
	}
	e.Author = presentation.BrandAuthor("Account linking")
	embedField(e, "Server", presentation.SafeName(server, 80), false)
	msg := &discordgo.MessageSend{Embeds: []*discordgo.MessageEmbed{e}, AllowedMentions: &discordgo.MessageAllowedMentions{}}
	if !l.send(ctx, guildID, serverID, msg) {
		slog.Warn("component=link_enforcement", "event", "notice_not_posted", "server_id", serverID)
	}
}

// sendLinkEnforcementNotice posts to the staff channel the server already has, and nowhere else.
func (a *App) sendLinkEnforcementNotice(ctx context.Context, guildID, serverID int64, msg *discordgo.MessageSend) bool {
	if a.ChannelRoutes == nil || a.Discord == nil || a.Discord.Session() == nil {
		return false
	}
	for _, route := range []string{"ADMIN_LOGS", "ADMIN_ALERTS"} {
		id, _, err := a.ChannelRoutes.Resolve(ctx, guildID, serverID, route)
		if err != nil || id == "" || !a.adminAlertsChannelAllowed(ctx, "link_enforcement", guildID, serverID, id) {
			continue
		}
		if _, err := a.feedSender(serverID).ChannelMessageSendComplex(id, msg); err != nil {
			slog.Warn("component=link_enforcement", "event", "notice_failed", "server_id", serverID, "err", err.Error())
			continue
		}
		return true
	}
	return false
}
