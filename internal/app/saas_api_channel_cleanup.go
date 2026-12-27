package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Retired-channel cleanup: which recorded retired channels may be deleted, decided the same way
// for the preview (the retirable list of GET .../channels/layout and of a layout run) and for the
// confirmed deletion (POST .../channels/cleanup).
//
// A channel is deleted only when it is recorded as retired for this installation, still present
// with the recorded kind, referenced by no route and no other Champion feature, empty if it is a category, and not referenced by
// the Discord server's own settings (rules, community updates, safety alerts, system messages,
// widget, AFK). When Discord cannot be asked, the channel is kept.

// Reasons a retired channel is kept. NOT_RETIRABLE, REFERENCED, NOT_EMPTY, DISCORD_ERROR and GONE
// predate Phase 2.3; PROTECTED and UNVERIFIED were added by it.
const (
	cleanupNotRetirable = "NOT_RETIRABLE"
	cleanupReferenced   = "REFERENCED"
	cleanupNotEmpty     = "NOT_EMPTY"
	cleanupDiscordError = "DISCORD_ERROR"
	cleanupGone         = "GONE"
	// cleanupProtected: the Discord server itself uses the channel (see Protection), or Discord
	// refused the delete as required for a Community server (code 50074).
	cleanupProtected = "PROTECTED"
	// cleanupUnverified: Discord could not be asked whether the channel is protected, or whether
	// a channel missing from the listing is really gone. Nothing is concluded; the channel stays.
	cleanupUnverified = "UNVERIFIED"
)

// retiredChannelStore is cleanup's view of the retired-channel records;
// *repository.RetiredChannelRepository satisfies it.
type retiredChannelStore interface {
	List(ctx context.Context, organizationID, installationID int64) ([]repository.RetiredChannel, error)
	Forget(ctx context.Context, organizationID, installationID int64, channelID string) error
	// ChannelReferenced: a route of any installation points at the channel.
	ChannelReferenced(ctx context.Context, channelID string) (bool, error)
	// ChannelUsedByFeature: a feature with its own channel setting uses the channel.
	ChannelUsedByFeature(ctx context.Context, channelID string) (bool, error)
}

// retirableGuard is what deciding protection needs from Discord, read-only.
type retirableGuard interface {
	// GuildProtectedChannels returns the channels the guild's own settings point at, asked from
	// Discord now. An error means unknown.
	GuildProtectedChannels(guildID string) (map[string][]string, error)
	// ChannelConfirmedGone is true only when Discord itself answers Unknown Channel.
	ChannelConfirmedGone(channelID string) (bool, error)
}

// channelCleanupDiscord is the confirmed cleanup's Discord surface.
type channelCleanupDiscord interface {
	retirableGuard
	// ListAllGuildChannelsFresh lists the guild's channels from Discord, not from a cache.
	ListAllGuildChannelsFresh(guildID string) ([]discord.RawGuildChannel, error)
	DeleteGuildChannel(channelID string) error
}

var _ channelCleanupDiscord = (*discord.Client)(nil)

var errCleanupDiscordUnavailable = errors.New("discord cleanup surface unavailable")

// cleanupTarget is one recorded retired channel as it stands now.
type cleanupTarget struct {
	row     repository.RetiredChannel
	channel discord.RawGuildChannel
	// present: the channel is in the guild's channel listing.
	present bool
	// referenced: a route or another Champion feature uses the channel. unverified: whether one
	// does could not be established.
	referenced, unverified bool
	// children counts the channels a category would still hold after this cleanup.
	children int
	// protection answers whether the guild's settings point at the channel; ok false means it
	// could not be established. Asked last, and only for a channel every other check passed.
	protection func() (why []string, ok bool)
}

// cleanupVerdict is the single eligibility decision of preview and confirmation: "" when the
// channel may be deleted, otherwise why it is kept (and, for PROTECTED, which settings use it).
func cleanupVerdict(t cleanupTarget) (reason string, protection []string) {
	switch {
	case !t.present:
		return cleanupGone, nil
	case t.unverified:
		return cleanupUnverified, nil
	case t.referenced:
		return cleanupReferenced, nil
	case t.row.Kind == "CATEGORY" && t.children > 0:
		// Never delete a category that still holds channels (a customer may have moved their own
		// channels into it).
		return cleanupNotEmpty, nil
	case (t.channel.Type == discordgo.ChannelTypeGuildCategory) != (t.row.Kind == "CATEGORY"):
		return cleanupNotRetirable, nil
	}
	if t.protection == nil {
		return cleanupUnverified, nil
	}
	why, ok := t.protection()
	if !ok {
		return cleanupUnverified, nil
	}
	if len(why) > 0 {
		return cleanupProtected, append([]string(nil), why...)
	}
	return "", nil
}

// maxGoneChecksPerPreview bounds the direct channel lookups one preview may spend confirming that
// channels missing from the listing are really gone.
const maxGoneChecksPerPreview = 5

// currentRetirables returns the recorded retired channels that still exist and that no route
// references, each with the cleanup decision (Blocked) the confirmation would make right now.
// Rows for channels a route uses again, or that Discord confirms are gone, are forgotten; a
// channel that is merely missing from the listing keeps its row. manager is whether the reader is
// an OWNER/ADMIN of the installation: only they are told which channels the Discord server's own
// settings use.
func (a *App) currentRetirables(ctx context.Context, organizationID, installationID int64, discordGuildID string, manager bool) []RetirableChannel {
	if a.SaaSRetiredChannels == nil || a.saasDiscordVerifier == nil {
		return []RetirableChannel{}
	}
	guard, _ := a.saasDiscordVerifier.(retirableGuard)
	return previewRetirables(ctx, a.SaaSRetiredChannels, a.saasDiscordVerifier.ListAllGuildChannels, guard, organizationID, installationID, discordGuildID, manager)
}

// previewRetirables is currentRetirables' core. guard may be nil (protection then unverifiable).
func previewRetirables(ctx context.Context, store retiredChannelStore, list func(guildID string) ([]discord.RawGuildChannel, error), guard retirableGuard, organizationID, installationID int64, guildID string, manager bool) []RetirableChannel {
	out := []RetirableChannel{}
	rows, err := store.List(ctx, organizationID, installationID)
	if err != nil || len(rows) == 0 {
		return out
	}
	channels, err := list(guildID)
	if err != nil {
		return out
	}
	byID := make(map[string]discord.RawGuildChannel, len(channels))
	for _, ch := range channels {
		byID[ch.ID] = ch
	}
	protection := guildProtection(guard, guildID)

	type decided struct {
		target cleanupTarget
		reason string
		why    []string
	}
	var kept []decided
	deletable := map[string]bool{}
	goneChecks := 0
	// Channels are decided before categories: a category is empty for cleanup when everything
	// left in it would itself be deleted.
	for _, pass := range []bool{false, true} {
		for _, row := range rows {
			if (row.Kind == "CATEGORY") != pass {
				continue
			}
			ch, present := byID[row.ChannelID]
			if !present {
				// Not listed is not the same as deleted: forget the record only on Discord's own
				// word, and otherwise leave it for a later look.
				if guard != nil && goneChecks < maxGoneChecksPerPreview {
					goneChecks++
					if gone, gerr := guard.ChannelConfirmedGone(row.ChannelID); gerr == nil && gone {
						_ = store.Forget(ctx, organizationID, installationID, row.ChannelID)
					}
				}
				continue
			}
			routed, rerr := store.ChannelReferenced(ctx, row.ChannelID)
			if rerr == nil && routed {
				_ = store.Forget(ctx, organizationID, installationID, row.ChannelID)
				continue
			}
			t := cleanupTarget{row: row, channel: ch, present: true, unverified: rerr != nil, protection: func() ([]string, bool) { return protection(row.ChannelID) }}
			if rerr == nil {
				// Kept and shown, not forgotten: the feature may stop using it later.
				used, uerr := store.ChannelUsedByFeature(ctx, row.ChannelID)
				t.referenced, t.unverified = used, uerr != nil
			}
			if pass {
				for _, other := range channels {
					if other.ParentID == row.ChannelID && !deletable[other.ID] {
						t.children++
					}
				}
			}
			reason, why := cleanupVerdict(t)
			if reason == "" {
				deletable[row.ChannelID] = true
			}
			kept = append(kept, decided{target: t, reason: reason, why: why})
		}
	}
	// Report in recorded order.
	order := make(map[string]int, len(rows))
	for i, row := range rows {
		order[row.ChannelID] = i
	}
	sorted := make([]*decided, len(rows))
	for i := range kept {
		sorted[order[kept[i].target.row.ChannelID]] = &kept[i]
	}
	for _, d := range sorted {
		if d == nil {
			continue
		}
		if d.reason == cleanupProtected && !manager {
			// Which channels a server's settings use is for its managers only; other readers
			// cannot clean up anyway.
			continue
		}
		row := d.target.row
		out = append(out, RetirableChannel{ChannelID: row.ChannelID, ChannelName: d.target.channel.Name, Kind: row.Kind, Source: row.Source,
			FormerRoutes: row.FormerRoutes, ManagedByChampion: true, Blocked: d.reason, Protection: d.why})
	}
	return out
}

// guildProtection returns a lookup of the guild's protected channels that asks Discord once, on
// first use. A failed or impossible lookup answers ok=false for every channel.
func guildProtection(guard retirableGuard, guildID string) func(channelID string) ([]string, bool) {
	var (
		asked     bool
		protected map[string][]string
		failed    bool
	)
	return func(channelID string) ([]string, bool) {
		if !asked {
			asked = true
			if guard == nil {
				failed = true
			} else if p, err := guard.GuildProtectedChannels(guildID); err != nil {
				slog.Warn("component=saas_api", "msg", "guild protected channels lookup failed", "err", err.Error())
				failed = true
			} else {
				protected = p
			}
		}
		if failed {
			return nil, false
		}
		return protected[channelID], true
	}
}

// layoutReaderIsManager reports whether the acting user is an OWNER/ADMIN of the installation in
// the request path. Any failure reads as "not a manager".
func (a *App) layoutReaderIsManager(ctx context.Context, r *http.Request, organizationID int64) bool {
	if a.SaaSUsers == nil {
		return false
	}
	user, err := a.SaaSUsers.GetByDiscordID(ctx, strings.TrimSpace(r.Header.Get(actingUserHeader)))
	if err != nil || user == nil {
		return false
	}
	_, manager, err := a.organizationManager(ctx, organizationID, user, r.PathValue("installationID"))
	return err == nil && manager
}

func (a *App) cleanupRetiredChannels(ctx context.Context, organizationID, installationID int64, guildID string, channelIDs []string) (CleanupRetiredChannelsResponse, error) {
	d, ok := a.saasDiscordVerifier.(channelCleanupDiscord)
	if !ok {
		// Without the fresh listing and the protection lookup nothing can be verified: delete nothing.
		return CleanupRetiredChannelsResponse{Deleted: []RetirableChannel{}, Skipped: []CleanupSkippedChannel{}}, errCleanupDiscordUnavailable
	}
	resp, clearFields, err := cleanupRetired(ctx, a.SaaSRetiredChannels, d, organizationID, installationID, guildID, channelIDs)
	if len(clearFields) > 0 {
		a.clearLegacySetupFields(guildID, clearFields)
	}
	if err == nil {
		protected := 0
		for _, s := range resp.Skipped {
			if s.Reason == cleanupProtected {
				protected++
			}
		}
		slog.Info("component=saas_api", "event", "saas_retired_channels_cleaned", "installation_id", installationID, "deleted", len(resp.Deleted), "skipped", len(resp.Skipped), "protected", protected)
	}
	return resp, err
}

// cleanupRetired deletes only confirmed channels that pass cleanupVerdict against Discord as it
// is now: recorded as retired for this installation, unreferenced by every route and feature, still present
// with the recorded kind, empty for a category, and not used by the Discord server's own
// settings. The guild's protected channels are read again immediately before each deletion. A
// delete Discord refuses is reported and never repeated here. It returns the legacy GuildSetup
// fields to clear for the deleted channels.
func cleanupRetired(ctx context.Context, store retiredChannelStore, d channelCleanupDiscord, organizationID, installationID int64, guildID string, channelIDs []string) (CleanupRetiredChannelsResponse, []string, error) {
	resp := CleanupRetiredChannelsResponse{Deleted: []RetirableChannel{}, Skipped: []CleanupSkippedChannel{}}
	rows, err := store.List(ctx, organizationID, installationID)
	if err != nil {
		return resp, nil, err
	}
	recorded := map[string]repository.RetiredChannel{}
	for _, row := range rows {
		recorded[row.ChannelID] = row
	}
	channels, err := d.ListAllGuildChannelsFresh(guildID)
	if err != nil {
		return resp, nil, err
	}
	byID, children := indexGuildChannels(channels)
	// Channels before categories, so a category emptied by this cleanup can
	// go too.
	ordered := make([]string, 0, len(channelIDs))
	queued := map[string]bool{}
	for _, pass := range []string{"CHANNEL", "CATEGORY"} {
		for _, id := range channelIDs {
			if row, ok := recorded[strings.TrimSpace(id)]; ok && row.Kind == pass && !queued[row.ChannelID] {
				queued[row.ChannelID] = true
				ordered = append(ordered, row.ChannelID)
			}
		}
	}
	for _, id := range channelIDs {
		if _, ok := recorded[strings.TrimSpace(id)]; !ok {
			resp.Skipped = append(resp.Skipped, CleanupSkippedChannel{ChannelID: id, Reason: cleanupNotRetirable})
		}
	}
	var clearFields []string
	gone := func(row repository.RetiredChannel) {
		_ = store.Forget(ctx, organizationID, installationID, row.ChannelID)
		// Discord confirms the channel no longer exists: the legacy
		// pointer at it must go too, or a fallback binding (e.g. the
		// online counter) keeps targeting an Unknown Channel.
		if row.LegacyField != "" {
			clearFields = append(clearFields, row.LegacyField)
		}
		resp.Skipped = append(resp.Skipped, CleanupSkippedChannel{ChannelID: row.ChannelID, Reason: cleanupGone})
	}
	for i, id := range ordered {
		row := recorded[id]
		if row.Kind == "CATEGORY" && i > 0 {
			// Time has passed since the first listing, and somebody may have moved a channel
			// into this category: count its channels again.
			again, lerr := d.ListAllGuildChannelsFresh(guildID)
			if lerr != nil {
				slog.Warn("component=saas_api", "msg", "relist channels before category cleanup failed", "err", lerr.Error())
				resp.Skipped = append(resp.Skipped, CleanupSkippedChannel{ChannelID: id, ChannelName: byID[id].Name, Reason: cleanupUnverified})
				continue
			}
			byID, children = indexGuildChannels(again)
		}
		ch, present := byID[id]
		t := cleanupTarget{row: row, channel: ch, present: present, children: children[id]}
		if present {
			routed, rerr := store.ChannelReferenced(ctx, id)
			used := false
			if rerr == nil && !routed {
				used, rerr = store.ChannelUsedByFeature(ctx, id)
			}
			if rerr != nil {
				// Unknown is not unused. The rest of the request still gets its answers.
				slog.Warn("component=saas_api", "msg", "check retired channel references failed", "channel_id", id, "err", rerr.Error())
			}
			t.referenced, t.unverified = routed || used, rerr != nil
			// Asked from Discord now, for this channel: the last thing before its deletion.
			t.protection = func() ([]string, bool) { return guildProtection(d, guildID)(id) }
		}
		reason, why := cleanupVerdict(t)
		if reason == cleanupGone {
			// Missing from one listing proves nothing. Only Discord's own Unknown Channel does.
			if confirmed, gerr := d.ChannelConfirmedGone(id); gerr != nil || !confirmed {
				resp.Skipped = append(resp.Skipped, CleanupSkippedChannel{ChannelID: id, Reason: cleanupUnverified})
				continue
			}
			gone(row)
			continue
		}
		if reason != "" {
			resp.Skipped = append(resp.Skipped, CleanupSkippedChannel{ChannelID: id, ChannelName: ch.Name, Reason: reason, Protection: why})
			continue
		}
		if err := d.DeleteGuildChannel(id); err != nil {
			switch {
			case discord.IsCommunityRequiredChannelError(err):
				// The server's settings changed after the check above. The channel, its record
				// and every pointer at it stay as they are, and the delete is not repeated.
				slog.Warn("component=saas_api", "event", "saas_retired_channel_protected", "installation_id", installationID, "channel_id", id)
				resp.Skipped = append(resp.Skipped, CleanupSkippedChannel{ChannelID: id, ChannelName: ch.Name, Reason: cleanupProtected, Protection: []string{discord.ProtectedCommunityRequired}})
			case discord.IsUnknownChannelError(err):
				// Somebody deleted it between the listing and this call.
				gone(row)
			default:
				slog.Warn("component=saas_api", "msg", "delete retired channel failed", "channel_id", id, "err", err.Error())
				resp.Skipped = append(resp.Skipped, CleanupSkippedChannel{ChannelID: id, ChannelName: ch.Name, Reason: cleanupDiscordError})
			}
			continue
		}
		_ = store.Forget(ctx, organizationID, installationID, id)
		if row.LegacyField != "" {
			clearFields = append(clearFields, row.LegacyField)
		}
		resp.Deleted = append(resp.Deleted, RetirableChannel{ChannelID: id, ChannelName: ch.Name, Kind: row.Kind, Source: row.Source, FormerRoutes: row.FormerRoutes, ManagedByChampion: true})
	}
	return resp, clearFields, nil
}

// indexGuildChannels returns the channels by ID and how many channels each category holds.
func indexGuildChannels(channels []discord.RawGuildChannel) (map[string]discord.RawGuildChannel, map[string]int) {
	byID := make(map[string]discord.RawGuildChannel, len(channels))
	children := map[string]int{}
	for _, ch := range channels {
		byID[ch.ID] = ch
		if ch.ParentID != "" {
			children[ch.ParentID]++
		}
	}
	return byID, children
}
