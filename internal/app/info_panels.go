package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/jackc/pgx/v5"

	"github.com/yourname/dayz-killfeed/internal/dayzmap"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/infopanels"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The information panels an owner writes (docs/INFO_PANELS.md):
//
//	GET  …/channels/info-panels                every panel with its content and whether it is up
//	PUT  …/channels/info-panels/{key}          save content, choose the channel, switch on or off
//	POST …/channels/info-panels/{key}/preview  what content would look like; sends nothing
//
// Reading needs membership of the organization; every change needs OWNER or ADMIN.
//
// The text never changes by itself, so the worker only looks after the messages: it puts back one
// somebody deleted and finishes a write Discord refused. discord.RoutePanels does the rest: one
// message per panel, edited in place, remembered across restarts.

const (
	infoPanelsEvery   = 10 * time.Minute
	infoPanelTimeout  = 20 * time.Second
	infoPanelWriteGap = 400 * time.Millisecond
)

type infoBoards struct {
	repo   *repository.InfoPanelRepository
	panels *discord.RoutePanels
	gap    time.Duration
	// extra is a button Champion adds under the owner's own on some panels (member onboarding).
	// An error leaves the posted panel as it is.
	extra func(ctx context.Context, guildRowID int64, key string) ([]discordgo.MessageComponent, error)
	// turn is held while one panel is written. The panel is read again inside it, so a pass that
	// began before a change never writes what it read earlier.
	turn chan struct{}
}

func newInfoBoards(repo *repository.InfoPanelRepository, panels *discord.RoutePanels) *infoBoards {
	return &infoBoards{repo: repo, panels: panels, gap: infoPanelWriteGap, turn: make(chan struct{}, 1)}
}

func (b *infoBoards) Run(ctx context.Context) {
	ticker := time.NewTicker(infoPanelsEvery)
	defer ticker.Stop()
	for {
		b.syncAll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (b *infoBoards) syncAll(ctx context.Context) {
	list, err := b.repo.All(ctx)
	if err != nil {
		slog.Warn("component=info_panels", "event", "list_failed", "err", err.Error())
		return // unknown is not "switched off": every panel stays
	}
	for _, p := range list {
		if ctx.Err() != nil {
			return
		}
		if wrote, err := b.syncOne(ctx, p.InstallationID, p.Key, false); err != nil {
			slog.Warn("component=info_panels", "event", "sync_failed", "installation_id", p.InstallationID, "panel", p.Key, "err", err.Error())
		} else if wrote {
			select {
			case <-ctx.Done():
				return
			case <-time.After(b.gap):
			}
		}
	}
}

// syncOne makes Discord match one stored panel and reports whether it wrote anything. now asks for
// a channel that was refused, or a message confirmed a moment ago, to be tried again at once.
func (b *infoBoards) syncOne(ctx context.Context, installationID int64, key string, now bool) (wrote bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	select {
	case b.turn <- struct{}{}:
		defer func() { <-b.turn }()
	case <-ctx.Done():
		return false, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(ctx, infoPanelTimeout)
	defer cancel()
	p, ok, err := b.repo.Get(ctx, installationID, key)
	if err != nil || !ok {
		return false, err
	}
	var channels []string
	var content infopanels.Content
	if p.Enabled && p.ChannelID != "" {
		if err := json.Unmarshal(p.Content, &content); err != nil {
			return false, fmt.Errorf("stored content: %w", err)
		}
		if err := content.Validate(); err != nil {
			return false, fmt.Errorf("stored content: %w", err)
		}
		channels = []string{p.ChannelID}
	}
	var extra []discordgo.MessageComponent
	if b.extra != nil && len(channels) > 0 {
		if extra, err = b.extra(ctx, p.GuildRowID, p.Key); err != nil {
			return false, err
		}
	}
	if now {
		b.panels.RetryNow(p.GuildRowID, p.PanelKey())
		b.panels.VerifyNow(p.GuildRowID, p.PanelKey(), p.ChannelID)
	}
	res, err := b.panels.SyncEach(ctx, p.GuildRowID, p.PanelKey(), channels, func(string) (discord.PanelContent, error) {
		built := content.Build(p.DiscordGuildID)
		built.Components = append(built.Components, extra...)
		return built, nil
	}, true)
	if err == nil && res.Errors > 0 {
		err = errors.New("discord did not accept the panel; it is tried again")
	}
	return res.Created+res.Updated+res.Removed > 0, err
}

// Status of one information panel.
const (
	infoPanelOff     = "OFF"
	infoPanelLive    = "LIVE"
	infoPanelMissing = "NOT_POSTED" // switched on, but its message is not up
)

type InfoPanelDTO struct {
	infopanels.Kind
	Enabled   bool                `json:"enabled"`
	ChannelID string              `json:"channelId"`
	Content   *infopanels.Content `json:"content"` // null: nothing written yet
	Status    string              `json:"status"`
	MessageID string              `json:"messageId,omitempty"`
}

type InfoPanelsResponse struct {
	Panels []InfoPanelDTO `json:"panels"`
}

// infoPanelUpdate changes only what it names.
type infoPanelUpdate struct {
	Enabled   *bool               `json:"enabled"`
	ChannelID *string             `json:"channelId"`
	Content   *infopanels.Content `json:"content"`
}

func (a *App) infoPanelRequest(w http.ResponseWriter, r *http.Request, write bool) (context.Context, context.CancelFunc, moduleAccount, bool) {
	org, inst, _, ok := a.requireLayoutScope(w, r, write)
	if !ok {
		return nil, nil, moduleAccount{}, false
	}
	if a.InfoPanels == nil || a.infoBoards == nil {
		writeSaaSError(w, codeInternalError, "information panels are unavailable")
		return nil, nil, moduleAccount{}, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	if write {
		cancel()
		ctx, cancel = layoutContext(r, 30*time.Second) // finishes even when the website stops waiting
	}
	acc, ok := a.moduleAccount(ctx, w, org, inst)
	if !ok {
		cancel()
		return nil, nil, acc, false
	}
	return ctx, cancel, acc, true
}

func infoPanelKind(w http.ResponseWriter, r *http.Request) (infopanels.Kind, bool) {
	k, ok := infopanels.ByKey(r.PathValue("key"))
	if !ok {
		writeSaaSError(w, codeNotFound, "unknown information panel")
	}
	return k, ok
}

func (a *App) writeInfoPanels(ctx context.Context, w http.ResponseWriter, acc moduleAccount) {
	list, err := a.InfoPanels.List(ctx, acc.org, acc.inst)
	var messages map[string]string
	if err == nil {
		messages, err = a.InfoPanels.Messages(ctx, acc.guildRowID)
	}
	if err != nil {
		slog.Warn("component=info_panels", "event", "overview_failed", "installation_id", acc.inst, "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not load the information panels")
		return
	}
	stored := map[string]repository.InfoPanel{}
	for _, p := range list {
		stored[p.Key] = p
	}
	out := InfoPanelsResponse{Panels: []InfoPanelDTO{}}
	for _, k := range infopanels.Kinds {
		d := InfoPanelDTO{Kind: k, Status: infoPanelOff}
		if p, ok := stored[k.Key]; ok {
			d.Enabled, d.ChannelID = p.Enabled, p.ChannelID
			var c infopanels.Content
			if json.Unmarshal(p.Content, &c) == nil && c.Title != "" {
				d.Content = &c
			}
			if p.Enabled {
				d.Status = infoPanelMissing
				id := messages[p.PanelKey()+"|"+p.ChannelID]
				if id != "" && !a.infoBoards.panels.HasFault(p.GuildRowID, p.PanelKey(), p.ChannelID) {
					d.Status, d.MessageID = infoPanelLive, id
				}
			}
		}
		out.Panels = append(out.Panels, d)
	}
	writeSaaSJSON(w, http.StatusOK, out)
}

func (a *App) handleInfoPanels(w http.ResponseWriter, r *http.Request) {
	ctx, cancel, acc, ok := a.infoPanelRequest(w, r, false)
	if !ok {
		return
	}
	defer cancel()
	a.writeInfoPanels(ctx, w, acc)
}

func (a *App) handleInfoPanelUpdate(w http.ResponseWriter, r *http.Request) {
	kind, ok := infoPanelKind(w, r)
	if !ok {
		return
	}
	ctx, cancel, acc, ok := a.infoPanelRequest(w, r, true)
	if !ok {
		return
	}
	defer cancel()
	req, ok := decodeJSONBody[infoPanelUpdate](w, r)
	if !ok {
		return
	}
	if req.Enabled == nil && req.ChannelID == nil && req.Content == nil {
		writeSaaSError(w, codeInvalidRequest, "enabled, channelId or content is required")
		return
	}
	var refusal string
	err := a.withLayoutLock(ctx, acc.guildID, func() error {
		p, _, err := a.InfoPanels.Get(ctx, acc.inst, kind.Key)
		if err != nil {
			return err
		}
		content := p.Content
		if len(content) == 0 {
			content = json.RawMessage(`{}`)
		}
		var c infopanels.Content
		if err := json.Unmarshal(content, &c); err != nil {
			return err
		}
		if req.Content != nil {
			c = req.Content.Clean()
			if err := c.Validate(); err != nil {
				refusal = err.Error()
				return nil
			}
			if content, err = json.Marshal(c); err != nil {
				return err
			}
		}
		if req.ChannelID != nil {
			p.ChannelID = strings.TrimSpace(*req.ChannelID)
		}
		if req.Enabled != nil {
			p.Enabled = *req.Enabled
		}
		if refusal, err = a.infoPanelRefusal(ctx, acc, kind, p, c); err != nil || refusal != "" {
			return err
		}
		return a.InfoPanels.Save(ctx, acc.org, acc.inst, kind.Key, p.Enabled, p.ChannelID, content)
	})
	switch {
	case refusal != "":
		writeSaaSError(w, codeInvalidRequest, refusal)
		return
	case errors.Is(err, repository.ErrLayoutBusy):
		writeSaaSError(w, codeConflict, layoutBusyMessage)
		return
	case errors.Is(err, pgx.ErrNoRows):
		writeSaaSError(w, codeNotFound, "installation not found")
		return
	case errors.Is(err, errInfoPanelDiscord):
		writeSaaSError(w, codeDiscordUnavailable, "Discord didn't answer, so nothing was saved")
		return
	case err != nil:
		slog.Warn("component=info_panels", "event", "save_failed", "installation_id", acc.inst, "panel", kind.Key, "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not save the panel")
		return
	}
	slog.Info("component=info_panels", "event", "saved", "installation_id", acc.inst, "panel", kind.Key)
	// The answer says whether the message is up; the worker finishes what could not be written now.
	if _, err := a.infoBoards.syncOne(ctx, acc.inst, kind.Key, true); err != nil {
		slog.Warn("component=info_panels", "event", "sync_failed", "installation_id", acc.inst, "panel", kind.Key, "err", err.Error())
	}
	a.writeInfoPanels(ctx, w, acc)
}

var errInfoPanelDiscord = errors.New("discord did not answer")

// infoPanelRefusal is why the panel can't be stored like this, or "". A channel must be the
// Discord server's own and free of any other Champion message; a panel that is switched on must be
// complete and postable, so nothing half-finished is ever published.
func (a *App) infoPanelRefusal(ctx context.Context, acc moduleAccount, kind infopanels.Kind, p repository.InfoPanel, c infopanels.Content) (string, error) {
	if p.ChannelID == "" && !p.Enabled && len(c.ChannelIDs()) == 0 {
		return "", nil
	}
	list, err := a.saasDiscordVerifier.ListAllGuildChannels(acc.guildID)
	if err != nil {
		return "", errInfoPanelDiscord
	}
	own, text := map[string]bool{}, map[string]bool{}
	for _, ch := range list {
		own[ch.ID], text[ch.ID] = true, panelCapable(ch)
	}
	if p.Enabled {
		if p.ChannelID == "" {
			return "choose a channel before switching the panel on", nil
		}
		if err := c.Validate(); err != nil {
			return err.Error(), nil
		}
	} else if p.ChannelID != "" && !own[p.ChannelID] {
		return "", nil // switching off a panel whose channel is gone must always work
	}
	for _, id := range c.ChannelIDs() {
		if !own[id] {
			return "a button opens a channel that isn't in this Discord server", nil
		}
	}
	if p.ChannelID == "" {
		return "", nil
	}
	if !own[p.ChannelID] {
		return "that channel isn't in this Discord server", nil
	}
	if !text[p.ChannelID] {
		return "choose a text channel", nil
	}
	routes, err := a.SaaSChannelRoutes.ListForInstallation(ctx, acc.org, acc.inst)
	if err != nil {
		return "", err
	}
	for _, rt := range routes {
		if rt.ChannelID == p.ChannelID {
			return "that channel is already used for another Champion feed", nil
		}
	}
	others, err := a.InfoPanels.List(ctx, acc.org, acc.inst)
	if err != nil {
		return "", err
	}
	for _, o := range others {
		if k, known := infopanels.ByKey(o.Key); known && o.Key != kind.Key && o.ChannelID == p.ChannelID {
			return "that channel already belongs to the panel " + k.Label, nil
		}
	}
	if p.Enabled {
		v := a.saasDiscordVerifier.Verify(acc.guildID, p.ChannelID)
		if v.GuildLookupFailed {
			return "", errInfoPanelDiscord
		}
		if !v.ChannelFound {
			return "Champion can't see that channel: give it View Channel, Send Messages, Embed Links and Read Message History there", nil
		}
		if len(v.Missing) > 0 {
			return "Champion needs " + strings.Join(v.Missing, ", ") + " in this channel", nil
		}
	}
	return "", nil
}

type InfoPanelPreview struct {
	Embed      *discordgo.MessageEmbed      `json:"embed"`
	Components []discordgo.MessageComponent `json:"components"`
}

// handleInfoPanelPreview renders the content sent, exactly as it would be posted.
func (a *App) handleInfoPanelPreview(w http.ResponseWriter, r *http.Request) {
	if _, ok := infoPanelKind(w, r); !ok {
		return
	}
	_, cancel, acc, ok := a.infoPanelRequest(w, r, false)
	if !ok {
		return
	}
	defer cancel()
	c, ok := decodeJSONBody[infopanels.Content](w, r)
	if !ok {
		return
	}
	c = c.Clean()
	if err := c.Validate(); err != nil {
		writeSaaSError(w, codeInvalidRequest, err.Error())
		return
	}
	built := c.Build(acc.guildID)
	writeSaaSJSON(w, http.StatusOK, InfoPanelPreview{Embed: built.Embed, Components: built.Components})
}

// statusBoardFacts is what the status board shows beside the logs' own story.
func (a *App) statusBoardFacts(ctx context.Context, guildRowID, serverID int64) discord.ServerStatusFacts {
	f := discord.ServerStatusFacts{Slots: a.knownServerSlots(serverID)}
	if a.InfoPanels != nil {
		key, err := a.InfoPanels.ServerMapKey(ctx, guildRowID, serverID)
		if err != nil {
			slog.Warn("component=server_status", "event", "map_lookup_failed", "server_id", serverID, "err", err.Error())
		} else if m, ok := dayzmap.Lookup(key); ok {
			f.MapName = m.DisplayName
		}
	}
	return f
}
