package discord

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/bounties"
	competitiveevents "github.com/yourname/dayz-killfeed/internal/events"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// EventStore is the narrow read surface EventCommandHandler needs from the
// events repository. Kept as an interface (rather than the concrete
// *repository.EventRepository) so cross-guild-leakage regression tests can
// fake it without a database.
type EventStore interface {
	GetRecentEvents(ctx context.Context, guildID int64, limit int) ([]repository.CompetitiveEvent, error)
	GetEvent(ctx context.Context, guildID, eventID int64) (*repository.CompetitiveEvent, error)
	Leaderboard(ctx context.Context, eventID int64, limit int) ([]repository.EventScore, error)
}

type EventCommandHandler struct {
	service *competitiveevents.Service
	events  EventStore
	guilds  GuildStore
}

func NewEventCommandHandler(service *competitiveevents.Service, events EventStore, guilds GuildStore) *EventCommandHandler {
	return &EventCommandHandler{service: service, events: events, guilds: guilds}
}

// leaderboardForGuild verifies the event belongs to the invoking guild before
// returning its leaderboard. Event IDs are a global sequence shared by every
// guild, so this ownership check is what prevents a guessed/iterated ID from
// leaking another guild's event data (cross-guild leakage guard).
func (h *EventCommandHandler) leaderboardForGuild(ctx context.Context, guildID, eventID int64, limit int) ([]repository.EventScore, error) {
	if _, err := h.events.GetEvent(ctx, guildID, eventID); err != nil {
		return nil, err
	}
	return h.events.Leaderboard(ctx, eventID, limit)
}
func RegisterEventCommands(session CommandRegistrar, guildID string) error {
	applicationID, err := ApplicationID(session)
	if err != nil {
		return err
	}
	cmd := &discordgo.ApplicationCommand{Name: "event", Description: "Champion competitive events", Options: []*discordgo.ApplicationCommandOption{{Name: "create", Description: "Create an event", Type: discordgo.ApplicationCommandOptionSubCommand, Options: []*discordgo.ApplicationCommandOption{{Name: "type", Description: "Event type", Type: discordgo.ApplicationCommandOptionString, Required: true}, {Name: "name", Description: "Event name", Type: discordgo.ApplicationCommandOptionString, Required: true}}}, {Name: "start", Description: "Start an event", Type: discordgo.ApplicationCommandOptionSubCommand, Options: []*discordgo.ApplicationCommandOption{{Name: "id", Description: "Event ID", Type: discordgo.ApplicationCommandOptionInteger, Required: true}}}, {Name: "end", Description: "End an event", Type: discordgo.ApplicationCommandOptionSubCommand, Options: []*discordgo.ApplicationCommandOption{{Name: "id", Description: "Event ID", Type: discordgo.ApplicationCommandOptionInteger, Required: true}}}, {Name: "cancel", Description: "Cancel an event", Type: discordgo.ApplicationCommandOptionSubCommand, Options: []*discordgo.ApplicationCommandOption{{Name: "id", Description: "Event ID", Type: discordgo.ApplicationCommandOptionInteger, Required: true}}}, {Name: "list", Description: "List events", Type: discordgo.ApplicationCommandOptionSubCommand}, {Name: "status", Description: "Show an event", Type: discordgo.ApplicationCommandOptionSubCommand, Options: []*discordgo.ApplicationCommandOption{{Name: "id", Description: "Event ID", Type: discordgo.ApplicationCommandOptionInteger, Required: true}}}, {Name: "leaderboard", Description: "Show event rankings", Type: discordgo.ApplicationCommandOptionSubCommand, Options: []*discordgo.ApplicationCommandOption{{Name: "id", Description: "Event ID", Type: discordgo.ApplicationCommandOptionInteger, Required: true}}}, {Name: "history", Description: "Show event history", Type: discordgo.ApplicationCommandOptionSubCommand}}}
	_, err = session.ApplicationCommandCreate(applicationID, guildID, cmd)
	return err
}
func (h *EventCommandHandler) Handle(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if h == nil || h.events == nil || h.guilds == nil || i == nil {
		respondEphemeral(s, i, ReplyAreUnavailable("Events"))
		return
	}
	_, gid, err := h.guilds.GetGuild(context.Background(), i.GuildID)
	if err != nil || gid == 0 {
		respondEphemeral(s, i, ReplyNotSetUp)
		return
	}
	opts := i.ApplicationCommandData().Options
	if len(opts) == 0 {
		return
	}
	sub := opts[0]
	switch sub.Name {
	case "list", "history":
		rows, err := h.events.GetRecentEvents(context.Background(), gid, 10)
		if err != nil {
			respondEphemeral(s, i, ReplyCouldNot("load the events"))
			return
		}
		var b strings.Builder
		b.WriteString("🔥 **Champion events**\n\n")
		for _, e := range rows {
			fmt.Fprintf(&b, "%d. **%s** — %s\n", e.ID, e.Name, e.Status)
		}
		if len(rows) == 0 {
			b.WriteString("No events yet.")
		}
		respondEphemeral(s, i, b.String())
	case "status":
		id := optionInt(sub, "id")
		e, err := h.events.GetEvent(context.Background(), gid, id)
		if err != nil {
			respondEphemeral(s, i, "Event not found.")
			return
		}
		respondEphemeral(s, i, fmt.Sprintf("🔥 **%s**\nType: %s\nStatus: %s", e.Name, e.Type, e.Status))
	case "leaderboard":
		id := optionInt(sub, "id")
		rows, err := h.leaderboardForGuild(context.Background(), gid, id, 10)
		if err != nil {
			respondEphemeral(s, i, ReplyCouldNot("load the event leaderboard"))
			return
		}
		var b strings.Builder
		fmt.Fprintf(&b, "🏆 **Event %d leaderboard**\n\n", id)
		for n, row := range rows {
			who := strconv.FormatInt(row.PlayerID, 10)
			if row.FactionID > 0 {
				who = row.FactionLabel
				if who == "" {
					who = "faction " + strconv.FormatInt(row.FactionID, 10)
				}
			}
			fmt.Fprintf(&b, "%d. %s — %.1f\n", n+1, who, row.Score)
		}
		respondEphemeral(s, i, b.String())
	case "create":
		if !isAdminInteraction(i) {
			respondEphemeral(s, i, ReplyNeedsManageServer)
			return
		}
		if h.service == nil {
			respondEphemeral(s, i, ReplyIsUnavailable("The event service"))
			return
		}
		typ := optionString(sub, "type")
		name := optionString(sub, "name")
		cfg := any(competitiveevents.MostKillsConfig{})
		switch typ {
		case competitiveevents.TypeLongestKill:
			cfg = competitiveevents.LongestKillConfig{}
		case competitiveevents.TypeKillStreak:
			cfg = competitiveevents.KillStreakConfig{}
		case competitiveevents.TypeFactionKills:
			cfg = competitiveevents.FactionKillsConfig{EnemyFactionsOnly: true}
		case competitiveevents.TypeWeaponChallenge:
			cfg = competitiveevents.WeaponChallengeConfig{WeaponNames: []string{name}}
		case competitiveevents.TypeHeadshotHunt, competitiveevents.TypeFactionWarKills, competitiveevents.TypeMostKills:
		default:
			respondEphemeral(s, i, "Unsupported or malformed event type.")
			return
		}
		payload, _ := json.Marshal(cfg)
		created, err := h.service.Create(context.Background(), repository.CompetitiveEvent{GuildID: gid, Type: typ, Name: name, Status: competitiveevents.StatusDraft, Config: payload}, cfg, i.Member.User.ID)
		if err != nil {
			respondEphemeral(s, i, ReplyCouldNotBecause("create the event", err.Error()))
			return
		}
		respondEphemeral(s, i, fmt.Sprintf("🔥 Event created: **%s** (ID %d)", created.Name, created.ID))
	default:
		if !isAdminInteraction(i) {
			respondEphemeral(s, i, ReplyNeedsManageServer)
			return
		}
		id := optionInt(sub, "id")
		var err error
		switch sub.Name {
		case "start":
			err = h.service.Start(context.Background(), gid, id, time.Now().UTC())
		case "end":
			err = h.service.End(context.Background(), gid, id, time.Now().UTC())
		case "cancel":
			err = h.service.Cancel(context.Background(), gid, id)
		}
		if err != nil {
			respondEphemeral(s, i, ReplyCouldNotBecause("update the event", err.Error()))
			return
		}
		respondEphemeral(s, i, "Event updated.")
	}
}

// create places a bounty on the named player. A name one player carries is used as before. A
// name several players carry places nothing: the reply is the menu of player_choice.go, and the
// bounty is placed only after the admin picks one and the pick is checked again.
func (h *BountyCommandHandler) create(ctx context.Context, i *discordgo.InteractionCreate, gid int64, sub *discordgo.ApplicationCommandInteractionDataOption) *discordgo.InteractionResponseData {
	text := func(s string) *discordgo.InteractionResponseData {
		return &discordgo.InteractionResponseData{Content: s}
	}
	name := strings.TrimSpace(optionString(sub, "player"))
	points := optionInt(sub, "points")
	duration, durationErr := time.ParseDuration(optionString(sub, "duration"))
	placedBy := interactionMemberID(i)
	place := func(ctx context.Context, playerID int64) string {
		if durationErr != nil || points <= 0 {
			return "Use positive points and a valid duration."
		}
		// Guild-wide (no server), exactly as the command always behaved. The duration runs from
		// the moment the bounty is placed, which for a shared name is the moment of the pick.
		created, err := h.service.Place(ctx, bounties.PlaceRequest{GuildID: gid, TargetPlayerID: playerID, Amount: points, PlacedBy: placedBy, ExpiresAt: ptrTime(time.Now().UTC().Add(duration))})
		if err != nil {
			return ReplyCouldNotBecause("create the bounty", err.Error())
		}
		return fmt.Sprintf("🎯 Bounty created for %d Champion Points (ID %d).", created.RewardPoints, created.ID)
	}
	if durationErr != nil || points <= 0 {
		// Refused on the points or the duration alone. An unknown player is still reported
		// first, as before; no menu is opened for a command that cannot run.
		if h.names != nil {
			if matches, err := h.names.FindAllByDisplayName(ctx, gid, name); err == nil && len(matches) == 0 {
				return text(ReplyPlayerNotFound)
			}
		}
		return text(place(ctx, 0))
	}
	target := resolveNamedPlayer(ctx, h.names, h.choices, i, gid, name, fmt.Sprintf("place a bounty of **%s Champion Points** on", formatAmount(points)), true, place)
	switch {
	case target.Refusal != "":
		return text(target.Refusal)
	case target.Menu != nil:
		return target.Menu
	}
	return text(place(ctx, target.PlayerID))
}

type BountyCommandHandler struct {
	bounties *repository.BountyRepository
	service  *bounties.Service
	players  *repository.PlayerRepository
	guilds   GuildStore
	// names and choices decide who a new bounty is on when the name is shared (player_choice.go).
	names   PlayerNameLookup
	choices *PlayerChoices
}

// NewBountyCommandHandler builds the /bounty handler. Reads go straight to the
// repository; create/cancel go through the service so they are validated and
// reported to the bounty lifecycle feed like every other bounty change.
func NewBountyCommandHandler(b *repository.BountyRepository, svc *bounties.Service, p *repository.PlayerRepository, g GuildStore) *BountyCommandHandler {
	h := &BountyCommandHandler{bounties: b, service: svc, players: p, guilds: g}
	if p != nil {
		h.names = p
	}
	return h
}

// SetPlayerChoices enables the menu that asks which player is meant when /bounty create names
// one that several players carry. Without it such a command is refused.
func (h *BountyCommandHandler) SetPlayerChoices(c *PlayerChoices) {
	if h != nil {
		h.choices = c
	}
}
func RegisterBountyCommands(session CommandRegistrar, guildID string) error {
	applicationID, err := ApplicationID(session)
	if err != nil {
		return err
	}
	cmd := &discordgo.ApplicationCommand{Name: "bounty", Description: "Champion target bounties", Options: []*discordgo.ApplicationCommandOption{{Name: "create", Description: "Create a bounty", Type: discordgo.ApplicationCommandOptionSubCommand, Options: []*discordgo.ApplicationCommandOption{{Name: "player", Description: "Target player", Type: discordgo.ApplicationCommandOptionString, Required: true}, {Name: "points", Description: "Champion Points", Type: discordgo.ApplicationCommandOptionInteger, Required: true}, {Name: "duration", Description: "Duration such as 2h", Type: discordgo.ApplicationCommandOptionString, Required: true}}}, {Name: "list", Description: "List active bounties", Type: discordgo.ApplicationCommandOptionSubCommand}, {Name: "status", Description: "Show a target bounty", Type: discordgo.ApplicationCommandOptionSubCommand, Options: []*discordgo.ApplicationCommandOption{{Name: "player", Description: "Target player", Type: discordgo.ApplicationCommandOptionString, Required: true}}}, {Name: "cancel", Description: "Cancel a bounty", Type: discordgo.ApplicationCommandOptionSubCommand, Options: []*discordgo.ApplicationCommandOption{{Name: "id", Description: "Bounty ID", Type: discordgo.ApplicationCommandOptionInteger, Required: true}}}}}
	_, err = session.ApplicationCommandCreate(applicationID, guildID, cmd)
	return err
}
func (h *BountyCommandHandler) Handle(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if h == nil || h.bounties == nil || h.service == nil || h.players == nil || h.guilds == nil || i == nil {
		respondEphemeral(s, i, ReplyAreUnavailable("Bounties"))
		return
	}
	_, gid, err := h.guilds.GetGuild(context.Background(), i.GuildID)
	if err != nil || gid == 0 {
		respondEphemeral(s, i, ReplyNotSetUp)
		return
	}
	sub := i.ApplicationCommandData().Options[0]
	switch sub.Name {
	case "list":
		rows, err := h.bounties.ListBoardAll(context.Background(), gid, 5)
		if err != nil {
			respondEphemeral(s, i, ReplyCouldNot("load the bounties"))
			return
		}
		var b strings.Builder
		b.WriteString("🎯 **Champion bounties**\n\n")
		for n, row := range rows {
			fmt.Fprintf(&b, "%d. %s — %s Champion Points%s\n", n+1, sanitizeName(row.TargetName), formatAmount(row.Total), stackSuffix(row.Count))
		}
		respondEphemeral(s, i, b.String())
	case "status":
		name := optionString(sub, "player")
		pid, err := h.players.FindByDisplayName(context.Background(), gid, name)
		if err != nil {
			respondEphemeral(s, i, ReplyPlayerNotFound)
			return
		}
		total, count, err := h.bounties.ActiveTotal(context.Background(), gid, pid)
		if err != nil || count == 0 {
			respondEphemeral(s, i, "No active bounty.")
			return
		}
		others := 0
		if matches, err := h.names.FindAllByDisplayName(context.Background(), gid, name); err == nil && len(matches) > 1 {
			others = len(matches) - 1
		}
		respondEphemeral(s, i, fmt.Sprintf("🎯 **Active bounty**\n%s\n🏆 %s Champion Points%s", sanitizeName(name), formatAmount(total), stackSuffix(count))+sharedNameNote(others))
	case "create":
		if !isAdminInteraction(i) {
			respondEphemeral(s, i, ReplyNeedsManageServer)
			return
		}
		respondPrivate(s, i, h.create(context.Background(), i, gid, sub))
	case "cancel":
		if !isAdminInteraction(i) {
			respondEphemeral(s, i, ReplyNeedsManageServer)
			return
		}
		if _, err := h.service.Cancel(context.Background(), gid, optionInt(sub, "id")); err != nil {
			respondEphemeral(s, i, ReplyCouldNot("cancel the bounty"))
			return
		}
		respondEphemeral(s, i, "Bounty cancelled.")
	}
}
func ptrTime(t time.Time) *time.Time { return &t }

// stackSuffix notes how many bounties are stacked on a target ("" for one).
func stackSuffix(count int64) string {
	if count > 1 {
		return fmt.Sprintf(" (%d bounties)", count)
	}
	return ""
}
func optionString(o *discordgo.ApplicationCommandInteractionDataOption, name string) string {
	for _, v := range o.Options {
		if v.Name == name {
			return v.StringValue()
		}
	}
	return ""
}
func optionInt(o *discordgo.ApplicationCommandInteractionDataOption, name string) int64 {
	for _, v := range o.Options {
		if v.Name == name {
			return v.IntValue()
		}
	}
	return 0
}
