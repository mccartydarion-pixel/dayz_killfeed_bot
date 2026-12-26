package discord

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/presentation"
)

const routeKeyAdminAlerts = "ADMIN_ALERTS"

// AlertSeverity ranks an operational alert.
type AlertSeverity string

const (
	AlertWarning  AlertSeverity = "WARNING"
	AlertCritical AlertSeverity = "CRITICAL"
	AlertResolved AlertSeverity = "RESOLVED"
	// AlertInfo is a staff notice that needs a decision, not an outage.
	AlertInfo AlertSeverity = "INFO"
)

// Alert kinds the publisher emits today. Each one has a real source; kinds
// for systems that do not exist yet (autostart, file sync, payments, route
// permissions) are deliberately absent.
const (
	AlertKindADMStale        = "ADM_STALE"
	AlertKindNitradoFailure  = "NITRADO_API_FAILURE"
	AlertKindZoneIntrusion   = "ZONE_INTRUSION"
	AlertKindUAVIntrusion    = "UAV_INTRUSION"
	AlertKindBaseRadar       = "BASE_RADAR_INTRUSION"
	AlertKindZoneBanViolated = "ZONE_BAN_VIOLATION"
	// AlertKindBaseRequest: a player asked for a base to be registered.
	AlertKindBaseRequest = "BASE_REQUEST"
	// AlertKindRentPaused: the daily list of bases paused for unpaid rent.
	AlertKindRentPaused = "BASE_RENT_PAUSED"
	// AlertKindSecurityDigest: the weekly C.A.S.E. and base security summary (an automation).
	AlertKindSecurityDigest = "SECURITY_WEEKLY_DIGEST"
	// AlertKindPlayerAppeal: a player sent staff an appeal from the Player Hub.
	AlertKindPlayerAppeal = "PLAYER_APPEAL"
	// AlertKindMapRotation: Champion could not change the map (docs/MAP_ROTATION.md).
	AlertKindMapRotation = "MAP_ROTATION_FAILED"
	// AlertKindServerDown: the game server's log files stopped growing (docs/SERVER_DOWN_ALERT.md).
	AlertKindServerDown = "SERVER_DOWN"
	// AlertKindChannelAccess: Champion can no longer see, post in or rename one of its routed
	// channels (the channel was deleted, or the bot's role lost access to it).
	AlertKindChannelAccess = "CHANNEL_ACCESS"
	// AlertKindCaseWatchDigest labels the paid C.A.S.E. Watch digest embed. It is NOT an
	// operational kind: the ADMIN_ALERTS publisher refuses it (operationalAdminAlertKind), and the
	// durable digest outbox sends it only to the private C.A.S.E. status channel.
	AlertKindCaseWatchDigest = "CASE_WATCH_DIGEST"
)

// AdminAlert is one operational condition for one server.
type AdminAlert struct {
	GuildRowID, ServerID int64
	Kind                 string
	Severity             AlertSeverity
	Headline             string // e.g. "ADM stale"
	Detail               string
	Fields               [][2]string // name, value - already safe text
	At                   time.Time
	// SkipChannel suppresses the send when ADMIN_ALERTS resolves to it (the
	// source already posted there itself).
	SkipChannel string
}

const (
	adminAlertQueueSize = 64
	// admStaleAfter matches operations.ADMMonitor.ActiveStallAfter: the log has
	// not changed for this long while players are online.
	admStaleAfter = 5 * time.Minute
	// nitradoFailureAlertAfter consecutive failed ADM downloads raise an alert
	// (each single failure is already an ADM monitor diagnostic).
	nitradoFailureAlertAfter = 3
	adminAlertFooter         = presentation.FooterStaffOnly
)

// A duplicated numeric server ID in another guild must have independent alert state.
type alertScope struct{ guildRowID, serverID int64 }

type serverAlertState struct {
	stale            bool
	downloadFailures int
	failing          bool
}

// AdminAlertPublisher is the shared operational alert publisher for the
// ADMIN_ALERTS route. Sources report conditions; the publisher raises an
// alert on the transition into a condition and a resolution on the way out,
// never once per poll. Sends run on one goroutine behind a bounded queue, so
// no source can be stalled by Discord. With no ADMIN_ALERTS route nothing is
// sent (no fallback channel).
type AdminAlertPublisher struct {
	sender      HitSender
	resolver    RouteResolver
	serverNames ServerNameFunc
	queue       chan AdminAlert
	now         func() time.Time

	mu      sync.Mutex
	servers map[alertScope]*serverAlertState
	dropped int
	// dead holds ADMIN_ALERTS channels Discord refuses for good (deleted, or the bot may not
	// post there). Sending every alert into one only repeats the same failure, so such a
	// channel is tried once per adminAlertChannelRetry and reported once, not per alert.
	dead map[string]*deadAlertChannel
}

// deadAlertChannel is one ADMIN_ALERTS channel with a standing permanent fault.
type deadAlertChannel struct {
	class     string
	reason    string // ChannelFaultReason of the last refused send
	since     time.Time
	lastTried time.Time
	skipped   int // alerts not sent since the fault was reported
	// retryNow lets the next alert through as a probe without waiting for
	// adminAlertChannelRetry (RetryNow: the owner confirmed a repair).
	retryNow bool
}

// AlertChannelFault is the standing fault of one ADMIN_ALERTS channel, for the repair diagnosis.
// It names no alert and carries no alert text: what was not sent stays private.
type AlertChannelFault struct {
	ChannelID string
	Class     string // CounterFaultUnknownChannel | CounterFaultMissingPermissions
	Reason    string // ChannelFaultReason
	Since     time.Time
	LastTried time.Time
	NextRetry time.Time // the earliest time the next alert is sent as a probe
	Skipped   int       // alerts not sent since the fault was reported
}

// ChannelFault returns the standing fault of an ADMIN_ALERTS channel. ok is false when the
// channel has none (it works, or nothing was sent to it since the process started).
func (p *AdminAlertPublisher) ChannelFault(channelID string) (AlertChannelFault, bool) {
	if p == nil || channelID == "" {
		return AlertChannelFault{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	d := p.dead[channelID]
	if d == nil {
		return AlertChannelFault{}, false
	}
	out := AlertChannelFault{ChannelID: channelID, Class: d.class, Reason: d.reason, Since: d.since, LastTried: d.lastTried,
		NextRetry: d.lastTried.Add(adminAlertChannelRetry), Skipped: d.skipped}
	if d.retryNow {
		out.NextRetry = d.lastTried
	}
	return out, true
}

// RetryNow lets the next alert for channelID through as a probe at once. It reports whether the
// channel had a standing fault. Nothing is sent here and the fault is not cleared: it ends when
// a send succeeds.
func (p *AdminAlertPublisher) RetryNow(channelID string) bool {
	if p == nil || channelID == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	d := p.dead[channelID]
	if d == nil {
		return false
	}
	d.retryNow = true
	return true
}

// adminAlertChannelRetry is how often a dead ADMIN_ALERTS channel is tried again. It matches
// routePanelFaultRetry, so a repaired channel carries alerts again within the same time.
const adminAlertChannelRetry = 10 * time.Minute

func NewAdminAlertPublisher(sender HitSender, resolver RouteResolver) *AdminAlertPublisher {
	return &AdminAlertPublisher{sender: sender, resolver: resolver, queue: make(chan AdminAlert, adminAlertQueueSize), now: time.Now, servers: map[alertScope]*serverAlertState{}, dead: map[string]*deadAlertChannel{}}
}

// SetServerNames adds the server's name to every alert.
func (p *AdminAlertPublisher) SetServerNames(f ServerNameFunc) {
	if p != nil {
		p.serverNames = f
	}
}

func (p *AdminAlertPublisher) state(guildRowID, serverID int64) *serverAlertState {
	key := alertScope{guildRowID: guildRowID, serverID: serverID}
	st := p.servers[key]
	if st == nil {
		st = &serverAlertState{}
		p.servers[key] = st
	}
	return st
}

// ObserveSnapshot evaluates one server's ADM snapshot for a stale log.
func (p *AdminAlertPublisher) ObserveSnapshot(guildRowID, serverID int64, snap killfeed.AdmSnapshot) {
	if p == nil {
		return
	}
	now := p.now()
	stale := snap.OnlineCount > 0 && !snap.LastLogChange.IsZero() && now.Sub(snap.LastLogChange) > admStaleAfter
	p.mu.Lock()
	st := p.state(guildRowID, serverID)
	changed := stale != st.stale
	st.stale = stale
	p.mu.Unlock()
	if !changed {
		return
	}
	if stale {
		p.Publish(AdminAlert{GuildRowID: guildRowID, ServerID: serverID, Kind: AlertKindADMStale, Severity: AlertWarning, Headline: "ADM stale",
			Detail: "The ADM log has stopped updating while players are online.",
			Fields: [][2]string{{"Last log change", presentation.Timestamp(snap.LastLogChange, 'R')}, {"Players online", presentation.FormatThousands(int64(snap.OnlineCount))}},
			At:     now})
		return
	}
	p.Publish(AdminAlert{GuildRowID: guildRowID, ServerID: serverID, Kind: AlertKindADMStale, Severity: AlertResolved, Headline: "ADM stale",
		Detail: "ADM log updates resumed.", At: now})
}

// ObserveDownload counts consecutive failed ADM downloads for one server.
func (p *AdminAlertPublisher) ObserveDownload(guildRowID int64, report killfeed.DownloadReport) {
	if p == nil {
		return
	}
	var alert *AdminAlert
	p.mu.Lock()
	st := p.state(guildRowID, report.ServerID)
	switch report.Result {
	case "failure":
		st.downloadFailures++
		if st.downloadFailures >= nitradoFailureAlertAfter && !st.failing {
			st.failing = true
			fields := [][2]string{{"Consecutive failures", presentation.FormatThousands(int64(st.downloadFailures))}}
			if report.ErrorClass != "" {
				fields = append(fields, [2]string{"Error", safeMonitorText(report.ErrorClass)})
			}
			alert = &AdminAlert{Kind: AlertKindNitradoFailure, Severity: AlertCritical, Headline: "Nitrado API failure",
				Detail: "ADM log downloads from Nitrado keep failing. Kills and events are delayed until they recover.", Fields: fields}
		}
	case "success", "success_no_new_events":
		st.downloadFailures = 0
		if st.failing {
			st.failing = false
			alert = &AdminAlert{Kind: AlertKindNitradoFailure, Severity: AlertResolved, Headline: "Nitrado API failure",
				Detail: "ADM log downloads recovered."}
		}
	}
	p.mu.Unlock()
	if alert != nil {
		alert.GuildRowID, alert.ServerID, alert.At = guildRowID, report.ServerID, p.now()
		p.Publish(*alert)
	}
}

// operationalAdminAlertKind is an explicit boundary: C.A.S.E. diagnostics,
// preview cards, or future finding events cannot enter the operational route.
func operationalAdminAlertKind(kind string) bool {
	switch kind {
	case AlertKindADMStale, AlertKindNitradoFailure, AlertKindZoneIntrusion,
		AlertKindUAVIntrusion, AlertKindBaseRadar, AlertKindZoneBanViolated, AlertKindBaseRequest, AlertKindRentPaused, AlertKindSecurityDigest, AlertKindPlayerAppeal, AlertKindMapRotation, AlertKindServerDown, AlertKindChannelAccess:
		return true
	default:
		return false
	}
}

// OperationalAdminAlertKind reports whether the ADMIN_ALERTS publisher sends kind.
func OperationalAdminAlertKind(kind string) bool { return operationalAdminAlertKind(kind) }

// Publish enqueues an alert without blocking; a full queue drops it.
func (p *AdminAlertPublisher) Publish(a AdminAlert) {
	if p == nil || !operationalAdminAlertKind(a.Kind) {
		return
	}
	if a.At.IsZero() {
		a.At = p.now()
	}
	select {
	case p.queue <- a:
	default:
		p.mu.Lock()
		p.dropped++
		n := p.dropped
		p.mu.Unlock()
		if n == 1 || n%50 == 0 { // bounded logging under a flood
			slog.Warn("component=admin_alerts", "event", "admin_alert_dropped", "kind", a.Kind, "server_id", a.ServerID, "dropped_total", n)
		}
	}
}

// Run sends queued alerts until ctx ends.
func (p *AdminAlertPublisher) Run(ctx context.Context) {
	if p == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case a := <-p.queue:
			p.send(ctx, a)
		}
	}
}

func (p *AdminAlertPublisher) send(ctx context.Context, a AdminAlert) {
	if !operationalAdminAlertKind(a.Kind) {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			slog.Error("component=admin_alerts", "msg", "send panic recovered", "panic", fmt.Sprint(r))
		}
	}()
	if p.sender == nil || p.resolver == nil {
		return
	}
	channel, found, err := p.resolver.Resolve(ctx, a.GuildRowID, a.ServerID, routeKeyAdminAlerts)
	if err != nil {
		slog.Warn("component=admin_alerts", "event", "channel_route_fallback", "route_key", routeKeyAdminAlerts, "server_id", a.ServerID, "reason", "lookup_error", "err", err.Error())
		return
	}
	if !found || channel == "" || channel == a.SkipChannel {
		return
	}
	if p.deadChannelSkip(channel) {
		return
	}
	name := ""
	if p.serverNames != nil {
		name = p.serverNames(a.ServerID)
	}
	_, err = p.sender.ChannelMessageSendComplex(channel, &discordgo.MessageSend{Embeds: []*discordgo.MessageEmbed{BuildAdminAlertEmbed(a, name)}})
	p.noteSendResult(channel, a, err)
}

// deadChannelSkip reports whether channel has a standing permanent fault and was tried within
// adminAlertChannelRetry: the alert is then not sent (and counted), since it could only fail the
// same way. Once the retry time has passed the next alert is sent as a probe.
func (p *AdminAlertPublisher) deadChannelSkip(channel string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	d := p.dead[channel]
	if d == nil || d.retryNow {
		return false
	}
	if p.now().Sub(d.lastTried) < adminAlertChannelRetry {
		d.skipped++
		return true
	}
	return false
}

// noteSendResult records the outcome of one send. A permanent fault is logged once, when the
// channel first refuses; later probes that fail the same way are silent. A success after a
// fault is logged once with how many alerts were not sent meanwhile. Any other failure is
// transient and logged as before.
func (p *AdminAlertPublisher) noteSendResult(channel string, a AdminAlert, err error) {
	class := ""
	if err != nil {
		class = permanentCounterFault(err)
	}
	p.mu.Lock()
	d := p.dead[channel]
	switch {
	case err == nil:
		delete(p.dead, channel)
	case class != "" && d != nil && d.class == class:
		d.lastTried, d.reason, d.retryNow = p.now(), ChannelFaultReason(err), false
	case class != "":
		p.dead[channel] = &deadAlertChannel{class: class, reason: ChannelFaultReason(err), since: p.now(), lastTried: p.now()}
	}
	p.mu.Unlock()
	switch {
	case err == nil && d != nil:
		slog.Info("component=admin_alerts", "event", "admin_alert_channel_restored", "server_id", a.ServerID, "guild_id", a.GuildRowID, "channel_id", channel, "alerts_not_sent", d.skipped)
	case err == nil:
	case class == "":
		slog.Warn("component=admin_alerts", "event", "admin_alert_send_failed", "kind", a.Kind, "server_id", a.ServerID, "err", err.Error())
	case d == nil || d.class != class:
		slog.Warn("component=admin_alerts", "event", "admin_alert_channel_unavailable", "kind", a.Kind, "server_id", a.ServerID, "guild_id", a.GuildRowID, "channel_id", channel, "fault_class", class,
			"msg", "the admin alerts channel refuses posts; alerts for it are not sent until it is repaired (tried again every 10 minutes)", "err", err.Error())
	}
}

// BuildAdminAlertEmbed renders one alert: amber for warnings, red for
// critical conditions, green when resolved, neutral for a notice - the
// palette's meanings, so an alert reads the same wherever it is posted.
func BuildAdminAlertEmbed(a AdminAlert, serverName string) *discordgo.MessageEmbed {
	title, color := "🚨 Admin alert", presentation.WarningAmber
	switch a.Severity {
	case AlertCritical:
		color = presentation.ErrorRed
	case AlertResolved:
		title, color = "✅ Alert resolved", presentation.SuccessGreen
	case AlertInfo:
		title, color = "📍 Staff notice", presentation.InfoSteel
	}
	embed := presentation.NewChampionEmbed(title, color)
	desc := "**" + a.Headline + "**"
	if strings.TrimSpace(a.Detail) != "" {
		desc += "\n" + a.Detail
	}
	embed.Description = desc
	if a.Severity != AlertResolved && a.Severity != AlertInfo {
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: "Severity", Value: presentation.EnumLabel(string(a.Severity)), Inline: true})
	}
	if strings.TrimSpace(serverName) != "" {
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: "Server", Value: presentation.SafeName(serverName, 60), Inline: true})
	}
	for _, f := range a.Fields {
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: f[0], Value: f[1], Inline: true})
	}
	embed.Footer = presentation.Footer("", adminAlertFooter) // the server is a field: staff read it first
	presentation.StampEmbed(embed, a.At)
	return embed
}

// IntrusionAdminAlert maps a zone engine event to an admin alert. Exits and
// suppressed events are not alerts.
func IntrusionAdminAlert(ev killfeed.IntrusionEvent) (AdminAlert, bool) {
	if ev.Suppressed {
		return AdminAlert{}, false
	}
	var kind, headline string
	severity := AlertWarning
	switch ev.Kind {
	case killfeed.AlertZoneIntrusion:
		kind, headline = AlertKindZoneIntrusion, "Zone intrusion"
	case killfeed.AlertUAVIntrusion:
		kind, headline = AlertKindUAVIntrusion, "UAV intrusion"
	case killfeed.AlertBaseRadarIntrusion:
		kind, headline = AlertKindBaseRadar, "Base radar intrusion"
	case killfeed.AlertZoneBanViolation:
		kind, headline, severity = AlertKindZoneBanViolated, "Zone ban violation", AlertCritical
	default:
		return AdminAlert{}, false
	}
	skip := ""
	if ev.Zone.AlertChannelID != nil {
		skip = *ev.Zone.AlertChannelID
	}
	who, zone := "A player", "a protected zone"
	if strings.TrimSpace(ev.Gamertag) != "" {
		who = "**" + presentation.SafeName(ev.Gamertag, presentation.MaxRankNameRunes) + "**"
	}
	if strings.TrimSpace(ev.Zone.Name) != "" {
		zone = "zone **" + presentation.SafeName(ev.Zone.Name, 60) + "**"
	}
	var fields [][2]string
	if strings.TrimSpace(ev.Zone.ZoneType) != "" {
		fields = append(fields, [2]string{"Zone type", presentation.EnumLabel(presentation.CleanName(ev.Zone.ZoneType, 40))})
	}
	return AdminAlert{
		GuildRowID: ev.Zone.GuildID, ServerID: ev.Zone.ServerID, Kind: kind, Severity: severity, Headline: headline,
		Detail: who + " entered " + zone + ".", Fields: fields, At: ev.At, SkipChannel: skip,
	}, true
}

// BuildCaseWatchDigestEmbed is observational, never an accusation, score or
// statement that no cheating occurred in a period without recorded evidence.
func BuildCaseWatchDigestEmbed(a AdminAlert, serverName string) *discordgo.MessageEmbed {
	embed := presentation.NewChampionEmbed("C.A.S.E. WATCH • OBSERVATION DIGEST", presentation.InfoSteel)
	embed.Description = "Persisted ADM source observations from the selected server. Counts describe collected evidence only; they are not cheat alerts or gameplay verdicts."
	if strings.TrimSpace(serverName) != "" {
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: "Server", Value: presentation.SafeName(serverName, 60), Inline: true})
	}
	for _, field := range a.Fields {
		if strings.TrimSpace(field[0]) == "" || strings.TrimSpace(field[1]) == "" {
			continue
		}
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: presentation.SafeName(field[0], 70), Value: presentation.SafeName(field[1], 150), Inline: true})
	}
	embed.Footer = &discordgo.MessageEmbedFooter{Text: "C.A.S.E. • SOURCE OBSERVATION ONLY • NO ENFORCEMENT"}
	presentation.StampEmbed(embed, a.At)
	return embed
}
