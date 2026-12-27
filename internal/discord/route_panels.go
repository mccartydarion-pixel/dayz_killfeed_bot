package discord

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// RoutePanelMessage is one recorded panel: message MessageID lives in ChannelID.
type RoutePanelMessage struct{ ChannelID, MessageID string }

// RoutePanelStore durably records which message holds a routed panel in which
// channel (implemented by repository.GuildRoutePanelRepository via an adapter).
type RoutePanelStore interface {
	List(ctx context.Context, guildRowID int64, routeKey string) ([]RoutePanelMessage, error)
	Upsert(ctx context.Context, guildRowID int64, routeKey, channelID, messageID string) error
	Delete(ctx context.Context, guildRowID int64, routeKey, channelID string) error
}

// RoutePanelAPI is the Discord surface RoutePanels needs; *SessionAPI satisfies it.
type RoutePanelAPI interface {
	ChannelMessageSendComplex(channelID string, embed *discordgo.MessageEmbed, components []discordgo.MessageComponent) (*discordgo.Message, error)
	ChannelMessageEditComplex(channelID, messageID string, embed *discordgo.MessageEmbed, components []discordgo.MessageComponent) (*discordgo.Message, error)
	ChannelMessage(channelID, messageID string) (*discordgo.Message, error)
	ChannelMessageDelete(channelID, messageID string) error
}

// PanelContent is what a routed panel message shows. Single-embed panels set
// Embed (unchanged behaviour). A panel that is one message carrying several
// embeds (the Auto Leaderboard) sets Embeds instead; when Embeds is non-empty
// it wins and the whole array is sent/edited in one call.
type PanelContent struct {
	Embed      *discordgo.MessageEmbed
	Embeds     []*discordgo.MessageEmbed
	Components []discordgo.MessageComponent
	// Files are attached to the message (an embed shows one with "attachment://<name>"). An edit
	// replaces the message's previous attachments with these.
	Files []PanelFile
}

// PanelFile is one attachment of a panel. The bytes are kept (not a reader) so a send that follows
// a failed edit can attach them again.
type PanelFile struct {
	Name, ContentType string
	Data              []byte
}

func (c PanelContent) discordFiles() []*discordgo.File {
	out := make([]*discordgo.File, 0, len(c.Files))
	for _, f := range c.Files {
		out = append(out, &discordgo.File{Name: f.Name, ContentType: f.ContentType, Reader: bytes.NewReader(f.Data)})
	}
	return out
}

// panelEmbeds is the content's embeds as one list.
func (c PanelContent) panelEmbeds() []*discordgo.MessageEmbed {
	if len(c.Embeds) > 0 {
		return c.Embeds
	}
	if c.Embed != nil {
		return []*discordgo.MessageEmbed{c.Embed}
	}
	return nil
}

// FileMessageAPI sends and edits a panel message that carries attachments. *SessionAPI implements
// it; on an API without it a panel's Files are left off.
type FileMessageAPI interface {
	ChannelMessageSendWithFiles(channelID string, embeds []*discordgo.MessageEmbed, components []discordgo.MessageComponent, files []*discordgo.File) (*discordgo.Message, error)
	ChannelMessageEditWithFiles(channelID, messageID string, embeds []*discordgo.MessageEmbed, components []discordgo.MessageComponent, files []*discordgo.File) (*discordgo.Message, error)
}

// MultiEmbedMessageAPI sends and edits ONE message carrying several embeds.
// *SessionAPI implements it. It is a separate, optional surface so every
// existing single-embed RoutePanelAPI/MessageEditor keeps working unchanged.
type MultiEmbedMessageAPI interface {
	ChannelMessageSendEmbeds(channelID string, embeds []*discordgo.MessageEmbed, components []discordgo.MessageComponent) (*discordgo.Message, error)
	ChannelMessageEditEmbeds(channelID, messageID string, embeds []*discordgo.MessageEmbed, components []discordgo.MessageComponent) (*discordgo.Message, error)
}

// sendPanel posts content as one message (multi-embed when Embeds is set).
func (p *RoutePanels) sendPanel(channelID string, content PanelContent) (*discordgo.Message, error) {
	if len(content.Files) > 0 {
		if api, ok := p.api.(FileMessageAPI); ok {
			return api.ChannelMessageSendWithFiles(channelID, content.panelEmbeds(), content.Components, content.discordFiles())
		}
	}
	if len(content.Embeds) > 0 {
		api, ok := p.api.(MultiEmbedMessageAPI)
		if !ok {
			return nil, errNoMultiEmbed
		}
		return api.ChannelMessageSendEmbeds(channelID, content.Embeds, content.Components)
	}
	return p.api.ChannelMessageSendComplex(channelID, content.Embed, content.Components)
}

// editPanel replaces an existing panel message's content in one edit.
func (p *RoutePanels) editPanel(channelID, messageID string, content PanelContent) (*discordgo.Message, error) {
	if len(content.Files) > 0 {
		if api, ok := p.api.(FileMessageAPI); ok {
			return api.ChannelMessageEditWithFiles(channelID, messageID, content.panelEmbeds(), content.Components, content.discordFiles())
		}
	}
	if len(content.Embeds) > 0 {
		api, ok := p.api.(MultiEmbedMessageAPI)
		if !ok {
			return nil, errNoMultiEmbed
		}
		return api.ChannelMessageEditEmbeds(channelID, messageID, content.Embeds, content.Components)
	}
	return p.api.ChannelMessageEditComplex(channelID, messageID, content.Embed, content.Components)
}

// RoutePanels reconciles guild-level persistent panels onto routed channels:
// exactly one message per (guild, route key, channel), recorded durably so a
// restart or a route change can never produce a second live copy.
type RoutePanels struct {
	api   RoutePanelAPI
	store RoutePanelStore
	mu    sync.Mutex

	// lastHash remembers the content last written per (guild, route key, channel)
	// so SyncEach can skip an edit that would change nothing. In-memory only: after
	// a restart the first pass re-edits once, which is harmless.
	lastHash map[string]string
	// faults records, per (guild, route key, channel), a permanent configuration fault
	// (the channel is gone, or the bot may not see or post in it: 403 / 404). Retrying
	// every sync cannot fix those; the channel is retried every routePanelFaultRetry
	// instead, and onFault is told once per fault transition so the guild's admins hear
	// about it (docs/SAAS_RUNTIME_ROUTING.md).
	faults  map[string]panelFault
	onFault func(guildRowID int64, routeKey, channelID, class string)
	now     func() time.Time
	// newFaults collects, per guild, the faults found since its last log line, so a guild whose
	// channels were all deleted is reported in one line, not one per panel. after schedules the
	// line (time.AfterFunc; a test replaces it).
	newFaults map[int64][]PanelFault
	after     func(d time.Duration, f func())

	// lastVerified is when the panel of (guild, route key, channel) was last written or seen on
	// Discord. A panel whose content does not change is otherwise never looked at, so one that
	// was deleted by hand would stay missing until its content changed: it is read back once per
	// routePanelVerifyEvery (route_syncer.go, the cadence static panels already use) instead.
	lastVerified map[string]time.Time
	// recheck marks panels whose message the next sync reads back whatever changed (VerifyNow).
	recheck map[string]bool
	// retireRetry is the earliest next attempt to delete a retired panel whose delete failed for
	// a reason that waiting can clear. Its record is kept meanwhile, so it is neither forgotten
	// (an orphan left live) nor tried on every pass.
	retireRetry map[string]time.Time
	// botID returns Champion's own user id ("" while unknown). With it, a recorded message that
	// turns out to be somebody else's is never deleted.
	botID func() string
}

// discordCodeEditOtherUsersMessage: "Cannot edit a message authored by another user".
const discordCodeEditOtherUsersMessage = 50005

// isForeignMessage reports that Discord refused an edit because the message is not Champion's.
func isForeignMessage(err error) bool {
	var rest *discordgo.RESTError
	return errors.As(err, &rest) && rest.Message != nil && rest.Message.Code == discordCodeEditOtherUsersMessage
}

// SetBotID tells the panels how to learn Champion's own user id. It is asked when a retired
// panel is about to be deleted, so a session that connects later is fine.
func (p *RoutePanels) SetBotID(fn func() string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.botID = fn
	p.mu.Unlock()
}

// retirable reports whether the recorded message may be deleted as a retired panel: it is, as
// far as Discord says, Champion's own. A message authored by someone else (a record that points
// at the wrong message) is left exactly where it is. A message that cannot be read is not
// judged here; the delete call gets Discord's own answer.
func (p *RoutePanels) retirable(channelID, messageID string) bool {
	if p.botID == nil {
		return true
	}
	own := p.botID()
	if own == "" {
		return true
	}
	msg, err := p.api.ChannelMessage(channelID, messageID)
	if err != nil || msg == nil || msg.Author == nil || msg.Author.ID == "" {
		return true
	}
	return msg.Author.ID == own
}

// panelFault is one channel's standing configuration fault.
type panelFault struct {
	Class string
	// Reason is what the last refused call said, as finely as Discord's error allows
	// (ChannelFaultReason). Diagnostic only.
	Reason    string
	Since     time.Time
	LastTried time.Time // the last Discord call made for this channel while faulted
	Attempts  int       // refused calls since Since
	// retryNow makes the next sync try the channel without waiting for routePanelFaultRetry
	// (RetryNow: the owner confirmed a repair). The fault itself stays until a call succeeds.
	retryNow bool
}

// routePanelFaultRetry is how often a channel with a standing fault is tried again.
const routePanelFaultRetry = 10 * time.Minute

// routePanelFaultSummaryDelay is how long new faults of one guild are collected before they are
// logged together. The panels of a guild sync within seconds of each other at startup.
const routePanelFaultSummaryDelay = 30 * time.Second

func NewRoutePanels(api RoutePanelAPI, store RoutePanelStore) *RoutePanels {
	return &RoutePanels{api: api, store: store, lastHash: make(map[string]string), faults: make(map[string]panelFault), now: time.Now, newFaults: make(map[int64][]PanelFault),
		lastVerified: make(map[string]time.Time), retireRetry: make(map[string]time.Time),
		after: func(d time.Duration, f func()) { time.AfterFunc(d, f) }}
}

// SetFaultHandler registers the callback for a new permanent fault on a routed channel. It
// runs on the syncing goroutine and must not block.
func (p *RoutePanels) SetFaultHandler(fn func(guildRowID int64, routeKey, channelID, class string)) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.onFault = fn
	p.mu.Unlock()
}

// Faults lists the standing channel faults: channels the bot cannot see, post in or that no
// longer exist, keyed by (guild row id, route key, channel id).
func (p *RoutePanels) Faults() []PanelFault {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]PanelFault, 0, len(p.faults))
	for key, f := range p.faults {
		var guildRowID int64
		var routeKey, channelID string
		if _, err := fmt.Sscanf(key, "%d|%s", &guildRowID, &routeKey); err != nil {
			continue
		}
		if i := strings.LastIndex(routeKey, "|"); i >= 0 {
			channelID, routeKey = routeKey[i+1:], routeKey[:i]
		}
		pf := PanelFault{GuildRowID: guildRowID, RouteKey: routeKey, ChannelID: channelID, Class: f.Class, Since: f.Since,
			Reason: f.Reason, LastTried: f.LastTried, Attempts: f.Attempts, NextRetry: f.LastTried.Add(routePanelFaultRetry), LastVerified: p.lastVerified[key]}
		if f.retryNow {
			pf.NextRetry = f.LastTried // due: the next sync tries it
		}
		out = append(out, pf)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.GuildRowID != b.GuildRowID {
			return a.GuildRowID < b.GuildRowID
		}
		if a.RouteKey != b.RouteKey {
			return a.RouteKey < b.RouteKey
		}
		return a.ChannelID < b.ChannelID
	})
	return out
}

// PanelFault is one entry of Faults.
type PanelFault struct {
	GuildRowID int64
	RouteKey   string
	ChannelID  string
	Class      string
	Since      time.Time
	// Added for the repair diagnosis (Phase 2.1). Reason refines Class (ChannelFaultReason);
	// LastTried is the last refused Discord call, NextRetry the earliest time the channel is
	// tried again on its own, Attempts the refused calls since Since.
	Reason    string
	LastTried time.Time
	NextRetry time.Time
	Attempts  int
	// LastVerified is VerifiedAt of the faulted slot: the last time Discord accepted this panel
	// there since the process started (zero: never).
	LastVerified time.Time
}

// faultSkip reports whether a channel with a standing fault is still inside its retry
// backoff. It changes nothing: the retry time is spent by the Discord call itself
// (markAttempt), so a pass that could not render the panel leaves the retry due. Caller
// holds p.mu.
func (p *RoutePanels) faultSkip(key string) bool {
	f, ok := p.faults[key]
	if !ok || f.retryNow {
		return false
	}
	return p.now().Sub(f.LastTried) < routePanelFaultRetry
}

// markAttempt records that a Discord call is about to be made for a faulted channel, which
// starts its next retry wait whatever the call answers (a rate limit or a timeout on the probe
// must not turn the slow retry into one per sync). Caller holds p.mu.
func (p *RoutePanels) markAttempt(key string) {
	if f, ok := p.faults[key]; ok {
		f.LastTried, f.retryNow = p.now(), false
		p.faults[key] = f
	}
}

// HasFault reports whether (guild, route key, channel) has a standing fault.
func (p *RoutePanels) HasFault(guildRowID int64, routeKey, channelID string) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.faults[fmt.Sprintf("%d|%s|%s", guildRowID, routeKey, channelID)]
	return ok
}

// RetryNow makes the next sync try the faulted channels of one guild's route at once instead
// of waiting out routePanelFaultRetry, and returns how many that is. routeKey also matches its
// per-server panels ("SERVER_RANKS" matches "SERVER_RANKS:30"). Nothing is cleared: a fault
// ends only when a Discord call for its channel succeeds, or its route leaves the channel.
func (p *RoutePanels) RetryNow(guildRowID int64, routeKey string) int {
	if p == nil || routeKey == "" {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	exact, perServer := fmt.Sprintf("%d|%s|", guildRowID, routeKey), fmt.Sprintf("%d|%s:", guildRowID, routeKey)
	n := 0
	for key, f := range p.faults {
		if strings.HasPrefix(key, exact) || strings.HasPrefix(key, perServer) {
			f.retryNow = true
			p.faults[key] = f
			n++
		}
	}
	return n
}

// VerifyNow makes the next sync of the panels of one guild's route in the given channel read the
// message back even when nothing changed, so one that somebody deleted is posted again at once
// (a repair, the dashboard's refresh). It makes no Discord call itself.
func (p *RoutePanels) VerifyNow(guildRowID int64, routeKey, channelID string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.recheck == nil {
		p.recheck = map[string]bool{}
	}
	p.recheck[fmt.Sprintf("%d|%s|%s", guildRowID, routeKey, channelID)] = true
}

// RetryDue reports whether a standing fault of one guild's route is due for another try: its
// backoff has run out, or RetryNow asked for it. routeKey also matches its per-server panels. A
// worker that only syncs when its content or routes change (the heatmap, the ranks boards, the
// auto leaderboard) asks this on its short tick, so the retry time shown to the owner is one the
// worker really keeps. It changes nothing and makes no Discord call.
func (p *RoutePanels) RetryDue(guildRowID int64, routeKey string) bool {
	if p == nil || routeKey == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	exact, perServer := fmt.Sprintf("%d|%s|", guildRowID, routeKey), fmt.Sprintf("%d|%s:", guildRowID, routeKey)
	for key := range p.faults {
		if (strings.HasPrefix(key, exact) || strings.HasPrefix(key, perServer)) && !p.faultSkip(key) {
			return true
		}
	}
	return false
}

// VerifiedAt is when the panel of (guild, route key, channel) was last written to or read back
// from Discord by this process (zero: not since it started). It is the only evidence that a
// destination works: a saved route, a retry request or another channel's success never sets it.
func (p *RoutePanels) VerifiedAt(guildRowID int64, routeKey, channelID string) time.Time {
	if p == nil {
		return time.Time{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastVerified[fmt.Sprintf("%d|%s|%s", guildRowID, routeKey, channelID)]
}

// VerifiedPanels is VerifiedAt for every panel of a guild, by "<route key>|<channel id>".
func (p *RoutePanels) VerifiedPanels(guildRowID int64) map[string]time.Time {
	out := map[string]time.Time{}
	if p == nil {
		return out
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	prefix := fmt.Sprintf("%d|", guildRowID)
	for key, at := range p.lastVerified {
		if strings.HasPrefix(key, prefix) {
			out[strings.TrimPrefix(key, prefix)] = at
		}
	}
	return out
}

// noteFault classifies err; a permanent fault is recorded (first time: reported through
// onFault) and true is returned. Caller holds p.mu.
func (p *RoutePanels) noteFault(key string, guildRowID int64, routeKey, channelID string, err error) bool {
	class := permanentCounterFault(err)
	if class == "" {
		return false
	}
	now := p.now()
	reason := ChannelFaultReason(err)
	if prev, ok := p.faults[key]; ok && prev.Class == class {
		prev.LastTried, prev.Reason, prev.retryNow = now, reason, false
		prev.Attempts++
		p.faults[key] = prev
		return true
	}
	p.faults[key] = panelFault{Class: class, Reason: reason, Since: now, LastTried: now, Attempts: 1}
	p.queueFaultSummary(PanelFault{GuildRowID: guildRowID, RouteKey: routeKey, ChannelID: channelID, Class: class, Since: now})
	if p.onFault != nil {
		go p.onFault(guildRowID, routeKey, channelID, class)
	}
	return true
}

// queueFaultSummary adds a new fault to its guild's next log line and, for the first one,
// schedules that line. Caller holds p.mu.
func (p *RoutePanels) queueFaultSummary(f PanelFault) {
	pending := p.newFaults[f.GuildRowID]
	p.newFaults[f.GuildRowID] = append(pending, f)
	if len(pending) > 0 || p.after == nil {
		return
	}
	guildRowID := f.GuildRowID
	p.after(routePanelFaultSummaryDelay, func() { p.logFaultSummary(guildRowID) })
}

// logFaultSummary writes one line for the faults collected for a guild: how many panels are
// paused, which routes, which channels and why.
func (p *RoutePanels) logFaultSummary(guildRowID int64) {
	p.mu.Lock()
	faults := p.newFaults[guildRowID]
	delete(p.newFaults, guildRowID)
	p.mu.Unlock()
	if len(faults) == 0 {
		return
	}
	routes, channels, classes := faultSummaryFields(faults)
	slog.Error("component=discord", "event", "route_panel_channel_fault", "guild_id", guildRowID, "panels", len(faults),
		"route_keys", routes, "channel_ids", channels, "fault_class", classes,
		"msg", "panel syncing paused for these channels; retried every 10 minutes until they are repaired")
}

// faultSummaryFields lists the routes, the distinct channels and the distinct fault classes of
// faults, each in first-seen order and comma separated.
func faultSummaryFields(faults []PanelFault) (routes, channels, classes string) {
	join := func(pick func(PanelFault) string) string {
		seen, out := map[string]bool{}, []string{}
		for _, f := range faults {
			if v := pick(f); !seen[v] {
				seen[v] = true
				out = append(out, v)
			}
		}
		return strings.Join(out, ",")
	}
	return join(func(f PanelFault) string { return f.RouteKey }), join(func(f PanelFault) string { return f.ChannelID }), join(func(f PanelFault) string { return f.Class })
}

// clearFault forgets a channel's standing fault after a successful Discord call. Caller holds p.mu.
func (p *RoutePanels) clearFault(key string) {
	if _, ok := p.faults[key]; ok {
		delete(p.faults, key)
		slog.Info("component=discord", "event", "route_panel_channel_fault_cleared", "key", key)
	}
}

// Recorded lists the messages currently recorded for (guildRowID, routeKey).
func (p *RoutePanels) Recorded(ctx context.Context, guildRowID int64, routeKey string) ([]RoutePanelMessage, error) {
	if p == nil || p.store == nil {
		return nil, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.store.List(ctx, guildRowID, routeKey)
}

// ChannelContent renders the panel for one routed channel. An error skips that
// channel for this pass (its existing message is left exactly as it is).
type ChannelContent func(channelID string) (PanelContent, error)

// PanelSyncResult reports what one Sync did.
type PanelSyncResult struct {
	Created, Updated, Removed int
	Errors                    int
	// Faulted counts the desired channels left with a standing fault (deleted, or the bot may
	// not use them): nothing is live there from this pass. They are not Errors, which stay the
	// transient failures; a caller that acts on "the routed panel is up" must read both.
	Faulted int
}

// Sync makes the panel for (guildRowID, routeKey) exist in every desired
// channel and, when cleanup is true, retires panels recorded for channels no
// longer desired. update=true re-edits existing messages with content (the
// dynamic leaderboard); update=false only verifies they still exist (static
// button panels) and leaves them untouched. A message is recreated only when
// Discord says it is gone - never on a transient error.
func (p *RoutePanels) Sync(ctx context.Context, guildRowID int64, routeKey string, desired []string, content PanelContent, update, cleanup bool) (PanelSyncResult, error) {
	return p.sync(ctx, guildRowID, routeKey, desired, func(string) (PanelContent, error) { return content, nil }, update, cleanup, false)
}

// SyncEach is Sync for panels whose content differs per channel (the bounty board
// shows each channel's own servers). It always updates existing messages, but skips
// an edit whose content is identical to what it last wrote, so a periodic
// reconcile does not touch Discord unless something changed.
func (p *RoutePanels) SyncEach(ctx context.Context, guildRowID int64, routeKey string, desired []string, contentFor ChannelContent, cleanup bool) (PanelSyncResult, error) {
	return p.sync(ctx, guildRowID, routeKey, desired, contentFor, true, cleanup, true)
}

func (p *RoutePanels) sync(ctx context.Context, guildRowID int64, routeKey string, desired []string, contentFor ChannelContent, update, cleanup, skipUnchanged bool) (PanelSyncResult, error) {
	var res PanelSyncResult
	if p == nil || p.api == nil || p.store == nil {
		return res, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	existing, err := p.store.List(ctx, guildRowID, routeKey)
	if err != nil {
		return res, err
	}
	recorded := make(map[string]string, len(existing))
	for _, e := range existing {
		recorded[e.ChannelID] = e.MessageID
	}
	hashKey := func(channelID string) string { return fmt.Sprintf("%d|%s|%s", guildRowID, routeKey, channelID) }

	want := make(map[string]bool, len(desired))
	for _, channelID := range desired {
		want[channelID] = true
		if p.faultSkip(hashKey(channelID)) {
			continue // a channel the bot cannot use: retried on its own, slower cadence
		}
		content, contentErr := contentFor(channelID)
		if contentErr != nil {
			res.Errors++
			slog.Warn("component=discord", "event", "route_panel_content_failed", "route_key", routeKey, "guild_id", guildRowID, "channel_id", channelID, "err", contentErr.Error())
			continue
		}
		hash := ""
		if skipUnchanged {
			hash = hashPanelContent(content)
		}
		messageID, has := recorded[channelID]
		_, faulted := p.faults[hashKey(channelID)]
		if has {
			if update {
				// A faulted channel is probed even with unchanged content: skipping it would
				// leave the fault standing for as long as the panel has nothing new to show.
				if skipUnchanged && !faulted && p.lastHash[hashKey(channelID)] == hash {
					// Nothing changed since the last write. The panel is still read back now and
					// then: an unchanged payload must not hide a panel that was deleted.
					if !p.recheck[hashKey(channelID)] && p.now().Sub(p.lastVerified[hashKey(channelID)]) < routePanelVerifyEvery {
						continue
					}
					p.markAttempt(hashKey(channelID))
					delete(p.recheck, hashKey(channelID))
					_, getErr := p.api.ChannelMessage(channelID, messageID)
					switch {
					case getErr == nil:
						p.lastVerified[hashKey(channelID)] = p.now()
						continue
					case !isUnknownMessage(getErr):
						if !p.noteFault(hashKey(channelID), guildRowID, routeKey, channelID, getErr) {
							res.Errors++
							slog.Warn("component=discord", "event", "route_panel_verify_failed", "route_key", routeKey, "guild_id", guildRowID, "channel_id", channelID, "err", getErr.Error())
						}
						continue
					}
					slog.Info("component=discord", "event", "route_panel_missing_reposting", "route_key", routeKey, "guild_id", guildRowID, "channel_id", channelID)
					delete(p.lastHash, hashKey(channelID))
					delete(p.lastVerified, hashKey(channelID))
					// The recorded message is gone: fall through and post a fresh one.
				} else {
					p.markAttempt(hashKey(channelID))
					_, editErr := p.editPanel(channelID, messageID, content)
					switch {
					case editErr == nil:
						res.Updated++
						p.clearFault(hashKey(channelID))
						p.lastVerified[hashKey(channelID)] = p.now()
						if skipUnchanged {
							p.lastHash[hashKey(channelID)] = hash
						}
						continue
					case isForeignMessage(editErr):
						// The record points at a message Champion did not write. It is not edited,
						// never deleted, and no longer treated as the panel: a fresh one is posted
						// and recorded in its place.
						slog.Warn("component=discord", "event", "route_panel_record_not_owned", "route_key", routeKey, "guild_id", guildRowID, "channel_id", channelID)
					case !isUnknownMessage(editErr):
						if !p.noteFault(hashKey(channelID), guildRowID, routeKey, channelID, editErr) {
							res.Errors++
							slog.Warn("component=discord", "event", "route_panel_update_failed", "route_key", routeKey, "guild_id", guildRowID, "channel_id", channelID, "err", editErr.Error())
						}
						continue
					}
				}
			} else {
				p.markAttempt(hashKey(channelID))
				_, getErr := p.api.ChannelMessage(channelID, messageID)
				switch {
				case getErr == nil:
					p.clearFault(hashKey(channelID))
					p.lastVerified[hashKey(channelID)] = p.now()
					continue
				case !isUnknownMessage(getErr):
					if !p.noteFault(hashKey(channelID), guildRowID, routeKey, channelID, getErr) {
						res.Errors++
						slog.Warn("component=discord", "event", "route_panel_verify_failed", "route_key", routeKey, "guild_id", guildRowID, "channel_id", channelID, "err", getErr.Error())
					}
					continue
				}
			}
			// The recorded message is gone: fall through and post a fresh one.
		}
		p.markAttempt(hashKey(channelID))
		msg, sendErr := p.sendPanel(channelID, content)
		if sendErr != nil || msg == nil {
			if sendErr != nil && p.noteFault(hashKey(channelID), guildRowID, routeKey, channelID, sendErr) {
				continue
			}
			res.Errors++
			if sendErr != nil {
				slog.Warn("component=discord", "event", "route_panel_send_failed", "route_key", routeKey, "guild_id", guildRowID, "channel_id", channelID, "err", sendErr.Error())
			}
			continue
		}
		p.clearFault(hashKey(channelID))
		if upErr := p.store.Upsert(ctx, guildRowID, routeKey, channelID, msg.ID); upErr != nil {
			// Not recorded: retire the message just posted, or the next sync
			// would post another copy next to it.
			_ = p.api.ChannelMessageDelete(channelID, msg.ID)
			res.Errors++
			slog.Warn("component=discord", "event", "route_panel_record_failed", "route_key", routeKey, "guild_id", guildRowID, "channel_id", channelID, "err", upErr.Error())
			continue
		}
		if skipUnchanged {
			p.lastHash[hashKey(channelID)] = hash
		}
		p.lastVerified[hashKey(channelID)] = p.now()
		res.Created++
	}

	if cleanup {
		for _, e := range existing {
			if want[e.ChannelID] {
				continue
			}
			if next, waiting := p.retireRetry[hashKey(e.ChannelID)]; waiting && p.now().Before(next) {
				continue // its delete failed a moment ago: tried again later, the record kept
			}
			if !p.retirable(e.ChannelID, e.MessageID) {
				// Not Champion's message: left where it is. Only the record goes.
				slog.Warn("component=discord", "event", "route_panel_retire_skipped_not_owned", "route_key", routeKey, "guild_id", guildRowID, "channel_id", e.ChannelID)
			} else if delErr := p.api.ChannelMessageDelete(e.ChannelID, e.MessageID); delErr != nil && !isUnknownMessage(delErr) {
				if ChannelReasonTransientKind(ChannelFaultReason(delErr)) {
					// Discord may accept it later. Dropping the record now would leave the old
					// panel live with nothing remembering it: keep it and try again.
					p.retireRetry[hashKey(e.ChannelID)] = p.now().Add(routePanelFaultRetry)
					res.Errors++
					slog.Warn("component=discord", "event", "route_panel_retire_deferred", "route_key", routeKey, "guild_id", guildRowID, "channel_id", e.ChannelID, "err", delErr.Error())
					continue
				}
				// Champion may not delete it (or see the channel) and waiting will not change that.
				slog.Warn("component=discord", "event", "route_panel_retire_failed", "route_key", routeKey, "guild_id", guildRowID, "channel_id", e.ChannelID, "err", delErr.Error(),
					"msg", "the retired panel could not be deleted; if it is still visible, delete that message by hand")
			}
			delete(p.retireRetry, hashKey(e.ChannelID))
			if delErr := p.store.Delete(ctx, guildRowID, routeKey, e.ChannelID); delErr != nil {
				res.Errors++
				continue
			}
			delete(p.lastHash, hashKey(e.ChannelID))
			delete(p.lastVerified, hashKey(e.ChannelID))
			res.Removed++
		}
		// A fault belongs to a channel the route points at. With the whole route known
		// (cleanup), one for a channel the route has left describes nothing any more.
		prefix := fmt.Sprintf("%d|%s|", guildRowID, routeKey)
		for key := range p.faults {
			if strings.HasPrefix(key, prefix) && !want[key[len(prefix):]] {
				delete(p.faults, key)
				slog.Info("component=discord", "event", "route_panel_channel_fault_cleared", "key", key, "reason", "route no longer uses the channel")
			}
		}
	}
	for channelID := range want {
		if _, ok := p.faults[hashKey(channelID)]; ok {
			res.Faulted++
		}
	}
	return res, nil
}

// routePanelRepo is the persistence surface RoutePanelStore adapts.
type routePanelRepo interface {
	List(ctx context.Context, guildRowID int64, routeKey string) ([]repository.GuildRoutePanel, error)
	Upsert(ctx context.Context, guildRowID int64, routeKey, channelID, messageID string) error
	Delete(ctx context.Context, guildRowID int64, routeKey, channelID string) error
}

type routePanelStoreAdapter struct{ repo routePanelRepo }

// NewRoutePanelStore adapts repository.GuildRoutePanelRepository to RoutePanelStore.
func NewRoutePanelStore(repo routePanelRepo) RoutePanelStore {
	return routePanelStoreAdapter{repo: repo}
}

func (a routePanelStoreAdapter) List(ctx context.Context, guildRowID int64, routeKey string) ([]RoutePanelMessage, error) {
	rows, err := a.repo.List(ctx, guildRowID, routeKey)
	if err != nil {
		return nil, err
	}
	out := make([]RoutePanelMessage, 0, len(rows))
	for _, r := range rows {
		out = append(out, RoutePanelMessage{ChannelID: r.ChannelID, MessageID: r.MessageID})
	}
	return out, nil
}

func (a routePanelStoreAdapter) Upsert(ctx context.Context, guildRowID int64, routeKey, channelID, messageID string) error {
	return a.repo.Upsert(ctx, guildRowID, routeKey, channelID, messageID)
}

func (a routePanelStoreAdapter) Delete(ctx context.Context, guildRowID int64, routeKey, channelID string) error {
	return a.repo.Delete(ctx, guildRowID, routeKey, channelID)
}
