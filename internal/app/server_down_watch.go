package app

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/livesync"
	"github.com/yourname/dayz-killfeed/internal/ownerops"
	"github.com/yourname/dayz-killfeed/internal/presentation"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The server-down alert and the restart lines of the status board (docs/SERVER_DOWN_ALERT.md).
// One alert goes out when a game server's log files have stopped growing for long enough that the
// game is not running; when they grow again that same message is edited to say so. The status
// board shows the game server's state, its last restart and about when the next one is due. The
// decisions are in ownerops (ServerDown, GameState); this file feeds them and posts the result.

const serverDownCheckEvery = time.Minute

// serverDownAfter is the wait before the alert: SERVER_DOWN_ALERT_MINUTES, default 20, never
// under 10. 0 or "off" switches the alert off.
func serverDownAfter() (time.Duration, bool) {
	raw := strings.TrimSpace(os.Getenv("SERVER_DOWN_ALERT_MINUTES"))
	if raw == "" {
		return ownerops.DefaultServerDownAfter, true
	}
	if strings.EqualFold(raw, "off") {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return ownerops.DefaultServerDownAfter, true
	}
	if n <= 0 {
		return 0, false
	}
	after := time.Duration(n) * time.Minute
	if after < ownerops.MinServerDownAfter {
		after = ownerops.MinServerDownAfter
	}
	return after, true
}

// serverDownState is one server's alert state. An open alert is also stored
// (server_down_alerts), so a restarted worker or bot goes on with it instead of reporting it again.
type serverDownState struct {
	alerted   bool
	downSince time.Time
}

// downSinceSlack absorbs the rounding of a stored downSince (the database keeps microseconds).
const downSinceSlack = time.Millisecond

// step folds one observation into the state and returns the alert to post, if any.
func (st *serverDownState) step(in ownerops.DownInput, guildID, serverID int64) *discord.AdminAlert {
	silentFor, down, known := ownerops.ServerDown(in)
	if !known {
		return nil
	}
	switch {
	case down && !st.alerted:
		st.alerted, st.downSince = true, in.LastGrowth
		return &discord.AdminAlert{GuildRowID: guildID, ServerID: serverID, Kind: discord.AlertKindServerDown, Severity: discord.AlertCritical,
			Headline: "Game server looks down",
			Detail:   "The server's log files have not changed for " + roughDuration(silentFor) + ". A running server writes to them every minute or two, so the game is most likely not running. Check the server in Nitrado and start it if it is stopped.",
			Fields:   [][2]string{{"Last log activity", presentation.Timestamp(in.LastGrowth, 'R')}},
			At:       in.Now}
	case !down && st.alerted && in.LastGrowth.Sub(st.downSince) > downSinceSlack:
		was := in.LastGrowth.Sub(st.downSince)
		from := st.downSince
		st.alerted, st.downSince = false, time.Time{}
		return &discord.AdminAlert{GuildRowID: guildID, ServerID: serverID, Kind: discord.AlertKindServerDown, Severity: discord.AlertResolved,
			Headline: "Game server is back",
			Detail:   "The server's log files are being written again. It was not running for " + roughDuration(was) + ".",
			Fields:   [][2]string{{"Stopped", presentation.Timestamp(from, 't')}, {"Back", presentation.Timestamp(in.LastGrowth, 't')}},
			At:       in.Now}
	}
	return nil
}

// roughDuration reads a duration the way staff would say it: "25 minutes", "3 hours 10 minutes".
func roughDuration(d time.Duration) string {
	mins := int(d.Round(time.Minute) / time.Minute)
	if mins < 1 {
		mins = 1
	}
	h, m := mins/60, mins%60
	switch {
	case h == 0:
		return presentation.Plural(int64(m), "minute", "minutes")
	case m == 0:
		return presentation.Plural(int64(h), "hour", "hours")
	}
	return fmt.Sprintf("%s %s", presentation.Plural(int64(h), "hour", "hours"), presentation.Plural(int64(m), "minute", "minutes"))
}

// serverDownInput reads what the live sync supervisor and the ADM reader know about one server.
// starts are the server-local start times of the runs seen so far.
func (a *App) serverDownInput(sup *livesync.Supervisor, serverID int64, after time.Duration, starts []time.Time, now time.Time) ownerops.DownInput {
	snap := sup.Snapshot()
	in := ownerops.DownInput{Now: now, After: after, ListingFailed: snap.ListingError != "", RunLength: ownerops.TypicalRunLength(starts)}
	if snap.LastListingAt != nil {
		in.LastListing = *snap.LastListingAt
	}
	for _, src := range snap.Sources {
		if src.LastGrowthAt != nil && src.LastGrowthAt.After(in.LastGrowth) {
			in.LastGrowth = *src.LastGrowthAt
		}
	}
	// The ADM is read by its own worker; a line from it is activity too.
	if v := a.feedWatch.view(serverID, now); v.Watching && v.Sample.LastLogLineAt.After(in.LastGrowth) {
		in.LastGrowth = v.Sample.LastLogLineAt
	}
	a.liveSyncMu.Lock()
	in.LastAnswer = a.gameAnswers[serverID]
	a.liveSyncMu.Unlock()
	// File names carry the server's own clock; the learned offset turns the newest into UTC.
	if boot := newestStart(snap); !boot.IsZero() && snap.UTCOffsetMinutes != nil {
		in.BootAt = boot.Add(-time.Duration(*snap.UTCOffsetMinutes) * time.Minute)
	}
	return in
}

// askGame asks Nitrado for the live player count once the logs have been still for a while, and
// remembers when the game answered. While a game runs the query names a count, 0 included. In the
// outages of December 2026 the count was gone within 5 minutes, although the status went on
// saying "started". One request a minute, only while the logs are still.
func (a *App) askGame(ctx context.Context, serverID int64, in ownerops.DownInput) {
	if in.LastGrowth.IsZero() || in.Now.Sub(in.LastGrowth) < ownerops.GameAnswerFrom {
		return
	}
	l := a.counterLoop()
	l.mu.Lock()
	src := l.sources[serverID]
	l.mu.Unlock()
	if src.live == nil || src.serviceID == "" {
		return
	}
	askCtx, cancel := context.WithTimeout(ctx, onlineCounterLiveTimeout)
	defer cancel()
	live, err := src.live.GameserverLive(askCtx, src.serviceID)
	if err != nil || !live.BelongsTo(src.serviceID) || !live.Running() || live.PlayerCurrent == nil {
		return
	}
	a.liveSyncMu.Lock()
	if a.gameAnswers == nil {
		a.gameAnswers = map[int64]time.Time{}
	}
	a.gameAnswers[serverID] = in.Now
	a.liveSyncMu.Unlock()
}

// newestStart is the newest server-local start time in the names of the engine reports being read.
func newestStart(snap livesync.Snapshot) time.Time {
	var newest time.Time
	for _, src := range snap.Sources {
		if src.Family == livesync.FamilyRPT && src.FileLocalStart != nil && src.FileLocalStart.After(newest) {
			newest = *src.FileLocalStart
		}
	}
	return newest
}

// knownStarts adds start to starts unless it is already there, keeping the newest 24.
func knownStarts(starts []time.Time, start time.Time) []time.Time {
	if start.IsZero() {
		return starts
	}
	for _, s := range starts {
		if s.Equal(start) {
			return starts
		}
	}
	starts = append(starts, start)
	if len(starts) > 24 {
		starts = starts[len(starts)-24:]
	}
	return starts
}

// storedStarts are the start times of the runs live sync has on record, oldest first.
func (a *App) storedStarts(ctx context.Context, row repository.GameServer) []time.Time {
	if a.LiveSync == nil {
		return nil
	}
	opCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	sources, err := a.LiveSync.LoadSources(opCtx, row.GuildID, row.ID)
	if err != nil {
		slog.Warn("component=server_down", "event", "starts_load_failed", "server_id", row.ID, "err", err.Error())
		return nil
	}
	var starts []time.Time
	for _, src := range sources {
		if src.Family == livesync.FamilyRPT && src.FileLocalStart != nil {
			starts = append(starts, *src.FileLocalStart)
		}
	}
	sort.Slice(starts, func(i, j int) bool { return starts[i].Before(starts[j]) })
	var out []time.Time
	for _, s := range starts {
		out = knownStarts(out, s)
	}
	return out
}

// gameServerStatus is what the status board shows for one server. While an alert is open the
// state stays "down" until the logs grow again, even through a check that cannot see the server.
func gameServerStatus(in ownerops.DownInput, st serverDownState) (discord.GameServerStatus, bool) {
	state := ownerops.GameState(in)
	if st.alerted {
		state = ownerops.GameDown
	}
	if state == ownerops.GameUnknown {
		return discord.GameServerStatus{}, false
	}
	g := discord.GameServerStatus{State: state, StartedAt: in.BootAt, NextRestart: in.NextRestart(), DownSince: st.downSince}
	// Whole minutes: the board is edited only when what it shows changes.
	g.NextRestart = g.NextRestart.Truncate(time.Minute)
	return g, true
}

// runServerDownWatch checks one server once a minute until ctx ends.
func (a *App) runServerDownWatch(ctx context.Context, row repository.GameServer, sup *livesync.Supervisor) {
	after, on := serverDownAfter()
	if !on || sup == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			slog.Error("component=server_down", "event", "watch_panic", "server_id", row.ID, "panic", fmt.Sprint(r))
		}
	}()
	ticker := time.NewTicker(serverDownCheckEvery)
	defer ticker.Stop()
	starts := a.storedStarts(ctx, row)
	notifier := &serverDownNotifier{transport: a.serverDownTransport(), targets: func() []alertTarget { return a.serverDownTargets(ctx, row) }, serverName: func() string { return a.serverName(row.ID) },
		staffOnly: func(channelID string) bool {
			return a.adminAlertsChannelAllowed(ctx, "server_down", row.GuildID, row.ID, channelID)
		}}
	w := &serverDownWatch{guildID: row.GuildID, serverID: row.ID, notifier: notifier}
	if a.DB != nil && a.DB.Pool != nil {
		w.store = repository.NewServerDownAlertRepository(a.DB.Pool)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			starts = knownStarts(starts, newestStart(sup.Snapshot()))
			if !w.ready(ctx) {
				continue
			}
			a.askGame(ctx, row.ID, a.serverDownInput(sup, row.ID, after, starts, now.UTC()))
			in := a.serverDownInput(sup, row.ID, after, starts, now.UTC())
			w.check(ctx, in)
			if g, known := gameServerStatus(in, w.st); known && a.ServerStatusBoard != nil {
				a.ServerStatusBoard.ObserveGame(row.ID, g)
			}
		}
	}
}

// serverDownStore keeps the open alert of a server (*repository.ServerDownAlertRepository).
type serverDownStore interface {
	Open(ctx context.Context, serverID int64) (*repository.ServerDownAlert, error)
	Save(ctx context.Context, serverID int64, alert repository.ServerDownAlert) error
	Close(ctx context.Context, serverID int64) error
}

const (
	serverDownStoreTimeout = 10 * time.Second
	// serverDownLoadTries: after this many failed reads of the stored alert the watch goes on
	// without it. A repeated alert is better than none.
	serverDownLoadTries = 5
)

// serverDownWatch is one server's alert: its state, its messages and where both are stored. A
// nil store keeps them in memory only.
type serverDownWatch struct {
	guildID, serverID int64
	st                serverDownState
	notifier          *serverDownNotifier
	store             serverDownStore
	loaded            bool
	loadTries         int
	// heldSince is when the logs went still for an alert that is held back because the game
	// answers; zero when none is.
	heldSince time.Time
}

// ready takes over the alert left open by the previous worker or process, once.
func (w *serverDownWatch) ready(ctx context.Context) bool {
	if w.loaded || w.store == nil {
		return true
	}
	opCtx, cancel := context.WithTimeout(ctx, serverDownStoreTimeout)
	defer cancel()
	open, err := w.store.Open(opCtx, w.serverID)
	if err != nil {
		w.loadTries++
		slog.Warn("component=server_down", "event", "alert_load_failed", "server_id", w.serverID, "try", w.loadTries, "err", err.Error())
		w.loaded = w.loadTries >= serverDownLoadTries
		return w.loaded
	}
	w.loaded = true
	if open != nil {
		w.st = serverDownState{alerted: true, downSince: open.DownSince}
		for _, m := range open.Messages {
			w.notifier.sent = append(w.notifier.sent, sentAlert{alertTarget: alertTarget{channelID: m.Channel, staff: m.Staff}, messageID: m.Message})
		}
	}
	return true
}

// check folds one observation in, posts or edits the alert, and stores what is open.
func (w *serverDownWatch) check(ctx context.Context, in ownerops.DownInput) {
	alert := w.st.step(in, w.guildID, w.serverID)
	w.logHold(in)
	if alert == nil {
		return
	}
	slog.Warn("component=server_down", "event", "server_down_"+strings.ToLower(string(alert.Severity)), "server_id", w.serverID, "guild_id", w.guildID,
		"restart_due", in.RestartDue())
	w.notifier.notify(*alert)
	if w.store == nil {
		return
	}
	// The messages are out: they are recorded even when the worker is stopping.
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serverDownStoreTimeout)
	defer cancel()
	var err error
	if w.st.alerted {
		open := repository.ServerDownAlert{DownSince: w.st.downSince}
		for _, s := range w.notifier.sent {
			open.Messages = append(open.Messages, repository.ServerDownMessage{Channel: s.channelID, Message: s.messageID, Staff: s.staff})
		}
		err = w.store.Save(opCtx, w.serverID, open)
	} else {
		err = w.store.Close(opCtx, w.serverID)
	}
	if err != nil {
		slog.Warn("component=server_down", "event", "alert_store_failed", "server_id", w.serverID, "err", err.Error())
	}
}

// logHold logs once when an alert is held back because the game still answers, and once how that
// ended: the logs grew again, or the alert went out after all. A check that cannot see the server
// ends nothing. In memory only: a restart during a hold logs its start again.
func (w *serverDownWatch) logHold(in ownerops.DownInput) {
	if w.heldSince.IsZero() {
		if !w.st.alerted && ownerops.HeldBack(in) {
			w.heldSince = in.LastGrowth
			slog.Info("component=server_down", "event", "server_down_held", "server_id", w.serverID, "guild_id", w.guildID,
				"silent_s", int(in.Now.Sub(in.LastGrowth).Seconds()), "answer_age_s", int(in.Now.Sub(in.LastAnswer).Seconds()), "restart_due", in.RestartDue())
		}
		return
	}
	outcome, silentFor := "logs_resumed", in.LastGrowth.Sub(w.heldSince)
	switch {
	case w.st.alerted:
		outcome, silentFor = "alert_sent", in.Now.Sub(w.heldSince)
	case silentFor <= 0:
		return
	}
	w.heldSince = time.Time{}
	slog.Info("component=server_down", "event", "server_down_hold_ended", "server_id", w.serverID, "guild_id", w.guildID,
		"outcome", outcome, "silent_s", int(silentFor.Seconds()))
}

// alertTransport is the little of Discord the notifier needs.
type alertTransport interface {
	Send(channelID string, msg *discordgo.MessageSend) (messageID string, err error)
	Edit(channelID, messageID string, embed *discordgo.MessageEmbed) error
}

// alertTarget is one place the alert goes: the staff alerts channel (staff) or the owner's DM.
type alertTarget struct {
	channelID string
	staff     bool
}

type sentAlert struct {
	alertTarget
	messageID string
}

// serverDownNotifier posts the down alert once and, when the server is back, edits those same
// messages instead of posting again: one message per outage in each place. serverDownWatch stores
// the message ids, so this also holds across a bot restart.
type serverDownNotifier struct {
	transport  alertTransport
	targets    func() []alertTarget // the staff alerts channel, already checked, and the owner's DM
	serverName func() string
	// staffOnly asks again whether a staff channel posted to earlier is still staff-only. An
	// outage can last hours: the channel may have been opened to players meanwhile.
	staffOnly func(channelID string) bool
	sent      []sentAlert
}

func (n *serverDownNotifier) notify(alert discord.AdminAlert) {
	if n == nil || n.transport == nil {
		return
	}
	msg := serverDownDM(alert, n.serverName())
	if alert.Severity == discord.AlertResolved && len(n.sent) > 0 {
		for _, s := range n.sent {
			if s.staff && (n.staffOnly == nil || !n.staffOnly(s.channelID)) {
				continue // held: neither edited nor posted anew, there or anywhere else
			}
			if err := n.transport.Edit(s.channelID, s.messageID, msg.Embeds[0]); err != nil {
				slog.Warn("component=server_down", "event", "alert_edit_failed", "server_id", alert.ServerID, "err", err.Error())
				if _, err := n.transport.Send(s.channelID, msg); err != nil {
					slog.Warn("component=server_down", "event", "alert_send_failed", "server_id", alert.ServerID, "err", err.Error())
				}
			}
		}
		n.sent = nil
		return
	}
	n.sent = nil
	for _, target := range n.targets() {
		id, err := n.transport.Send(target.channelID, msg)
		if err != nil {
			slog.Warn("component=server_down", "event", "alert_send_failed", "server_id", alert.ServerID, "err", err.Error())
			continue
		}
		if alert.Severity != discord.AlertResolved {
			n.sent = append(n.sent, sentAlert{alertTarget: target, messageID: id})
		}
	}
}

// sessionAlertTransport sends and edits through the bot's Discord session.
type sessionAlertTransport struct{ session *discordgo.Session }

func (t sessionAlertTransport) Send(channelID string, msg *discordgo.MessageSend) (string, error) {
	m, err := t.session.ChannelMessageSendComplex(channelID, msg)
	if err != nil {
		return "", err
	}
	return m.ID, nil
}

func (t sessionAlertTransport) Edit(channelID, messageID string, embed *discordgo.MessageEmbed) error {
	embeds := []*discordgo.MessageEmbed{embed}
	_, err := t.session.ChannelMessageEditComplex(&discordgo.MessageEdit{Channel: channelID, ID: messageID, Embeds: &embeds})
	return err
}

func (a *App) serverDownTransport() alertTransport {
	if a.Discord == nil || a.Discord.Session() == nil {
		return nil
	}
	return sessionAlertTransport{session: a.Discord.Session()}
}

// serverDownTargets are the channels the alert goes to: the server's staff alerts channel and the
// organization owner's DM. Either can be missing (no route, DMs closed, no owner on record).
func (a *App) serverDownTargets(ctx context.Context, row repository.GameServer) []alertTarget {
	var out []alertTarget
	opCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if a.ChannelRoutes != nil {
		ch, found, err := a.ChannelRoutes.Resolve(opCtx, row.GuildID, row.ID, "ADMIN_ALERTS")
		if err != nil {
			slog.Warn("component=server_down", "event", "route_lookup_failed", "server_id", row.ID, "err", err.Error())
		} else if found && ch != "" && a.adminAlertsChannelAllowed(opCtx, "server_down", row.GuildID, row.ID, ch) {
			// The staff channel only while it is staff-only; the owner's DM below is unaffected.
			out = append(out, alertTarget{channelID: ch, staff: true})
		}
	}
	if a.DB == nil || a.DB.Pool == nil || a.Discord == nil || a.Discord.Session() == nil {
		return out
	}
	ownerID, err := repository.NewCaseBaseRequestRepository(a.DB.Pool).OwnerDiscordForServer(opCtx, row.GuildID, row.ID)
	if err != nil {
		slog.Warn("component=server_down", "event", "owner_lookup_failed", "server_id", row.ID, "err", err.Error())
		return out
	}
	if ownerID == "" {
		return out
	}
	dm, err := a.Discord.Session().UserChannelCreate(ownerID)
	if err != nil {
		slog.Warn("component=server_down", "event", "owner_dm_failed", "server_id", row.ID, "err", err.Error())
		return out
	}
	return append(out, alertTarget{channelID: dm.ID})
}

// serverDownDM is the alert as a message. It carries no mention and no link.
func serverDownDM(alert discord.AdminAlert, serverName string) *discordgo.MessageSend {
	return &discordgo.MessageSend{
		Embeds:          []*discordgo.MessageEmbed{discord.BuildAdminAlertEmbed(alert, serverName)},
		AllowedMentions: &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}},
	}
}
