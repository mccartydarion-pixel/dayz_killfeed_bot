package discord

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/linking"
	"github.com/yourname/dayz-killfeed/internal/presentation"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// adminPerms is the minimum permission set required to run /setup.
const adminPerms = discordgo.PermissionAdministrator | discordgo.PermissionManageServer

// RegisterSetupCommand registers the admin-only /setup command with subcommands.
func RegisterSetupCommand(session CommandRegistrar, guildID string) error {
	applicationID, err := ApplicationID(session)
	if err != nil {
		return err
	}
	if session == nil {
		return fmt.Errorf("discord session is nil")
	}

	// No default-member permission: a mapped Champion administrator must see it (admin_gate.go);
	// isAdmin refuses everyone else.
	cmd := &discordgo.ApplicationCommand{
		Name:        "setup",
		Description: "Configure Champion Killfeed for this server",
		Options: []*discordgo.ApplicationCommandOption{
			{Name: "run", Description: "Set up Champion's Discord channels", Type: discordgo.ApplicationCommandOptionSubCommand},
			{Name: "status", Description: "Show Champion Killfeed configuration status", Type: discordgo.ApplicationCommandOptionSubCommand},
			{Name: "repair", Description: "Repair Champion's Discord channel layout", Type: discordgo.ApplicationCommandOptionSubCommand},
			{Name: "reset", Description: "Remove Champion Killfeed configuration (requires confirmation)", Type: discordgo.ApplicationCommandOptionSubCommand},
			{Name: "verified-role", Description: "Set the role auto-assigned when a /link request is verified", Type: discordgo.ApplicationCommandOptionSubCommand, Options: []*discordgo.ApplicationCommandOption{{Name: "role_id", Description: "Discord role ID", Type: discordgo.ApplicationCommandOptionString, Required: true}}},
			{Name: "unlink-player", Description: "Remove the Discord account linked to a gamertag (a wrong claim)", Type: discordgo.ApplicationCommandOptionSubCommand, Options: []*discordgo.ApplicationCommandOption{{Name: "player", Description: "The gamertag, exactly as in game", Type: discordgo.ApplicationCommandOptionString, Required: true}}},
			{Name: "onboarding", Description: "New members: rules, questions and account link before the member role", Type: discordgo.ApplicationCommandOptionSubCommand, Options: []*discordgo.ApplicationCommandOption{
				{Name: "mode", Description: "Leave out to see where everyone stands", Type: discordgo.ApplicationCommandOptionString, Choices: []*discordgo.ApplicationCommandOptionChoice{
					{Name: "Watch only: change nothing", Value: "WATCH"}, {Name: "On: give and remove the member role", Value: "ON"}, {Name: "Off", Value: "OFF"}}},
				{Name: "member_role", Description: "The role that opens the server", Type: discordgo.ApplicationCommandOptionRole}}},
		},
	}
	_, err = session.ApplicationCommandCreate(applicationID, guildID, cmd)
	return err
}

var (
	// ErrNoInstallation: the guild has no Champion installation, so there is
	// no channel layout to apply.
	ErrNoInstallation = errors.New("no Champion installation for this Discord server")
	// ErrMissingManageChannels: the bot cannot create channels here.
	ErrMissingManageChannels = errors.New("missing Manage Channels permission")
)

// SetupLayoutFunc applies the V2 channel layout for a Discord guild - the
// same engine the website's one-click setup and repair use.
type SetupLayoutFunc func(ctx context.Context, discordGuildID string) (SetupLayoutResult, error)

// SetupHandler processes /setup interactions with admin enforcement.
type SetupHandler struct {
	manager     *SetupManager
	guilds      GuildStore
	welcomeRepo *repository.WelcomeRepository
	layout      SetupLayoutFunc
	unlinker    PlayerUnlinker
	onboarding  SetupOnboardingFunc
}

// SetupOnboardingFunc changes what is not empty and answers with where the community stands.
type SetupOnboardingFunc func(ctx context.Context, discordGuildID, actorID, mode, roleID string) string

// SetOnboarding attaches /setup onboarding.
func (h *SetupHandler) SetOnboarding(fn SetupOnboardingFunc) {
	if h != nil {
		h.onboarding = fn
	}
}

const setupOnboardingTimeout = 2 * time.Minute

func (h *SetupHandler) handleOnboarding(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if h.onboarding == nil || i.Member == nil || i.Member.User == nil {
		respondEphemeral(s, i, ReplyIsUnavailable("Onboarding"))
		return
	}
	var mode, role string
	for _, o := range i.ApplicationCommandData().Options[0].Options {
		value, _ := o.Value.(string) // a role option carries the role's ID
		switch o.Name {
		case "mode":
			mode = value
		case "member_role":
			role = value
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), setupOnboardingTimeout)
	defer cancel()
	respondPrivate(s, i, &discordgo.InteractionResponseData{Content: h.onboarding(ctx, i.GuildID, i.Member.User.ID, mode, role), AllowedMentions: &discordgo.MessageAllowedMentions{}})
}

// PlayerUnlinker removes the link to a gamertag (*linking.LinkVerificationService).
type PlayerUnlinker interface {
	UnlinkPlayer(ctx context.Context, guildID int64, playerName string) (string, error)
}

// SetPlayerUnlinker attaches /setup unlink-player.
func (h *SetupHandler) SetPlayerUnlinker(u PlayerUnlinker) {
	if h != nil {
		h.unlinker = u
	}
}

// SetLayout attaches the V2 layout engine. Without it /setup creates nothing.
func (h *SetupHandler) SetLayout(fn SetupLayoutFunc) {
	if h != nil {
		h.layout = fn
	}
}

// NewSetupHandler creates a handler bound to a setup manager.
func NewSetupHandler(manager *SetupManager, extras ...any) *SetupHandler {
	h := &SetupHandler{manager: manager}
	for _, extra := range extras {
		switch value := extra.(type) {
		case GuildStore:
			h.guilds = value
		case *repository.WelcomeRepository:
			h.welcomeRepo = value
		}
	}
	return h
}

// Handle processes an incoming /setup interaction.
func (h *SetupHandler) Handle(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if i == nil || i.GuildID == "" {
		return
	}

	if !isAdmin(s, i) {
		respondEphemeral(s, i, ReplyNeedsPermission("run `/setup`"))
		return
	}

	sub := ""
	if len(i.ApplicationCommandData().Options) > 0 {
		sub = i.ApplicationCommandData().Options[0].Name
	}

	slog.Info("component=discord", "msg", "setup started", "guild_id", i.GuildID, "sub", sub)

	switch sub {
	case "status":
		h.handleStatus(s, i)
	case "run":
		h.handleSetup(s, i, false)
	case "repair":
		h.handleSetup(s, i, true)
	case "reset":
		h.handleReset(s, i)
	case "verified-role":
		h.handleVerifiedRole(s, i)
	case "unlink-player":
		h.handleUnlinkPlayer(s, i)
	case "onboarding":
		h.handleOnboarding(s, i)
	default:
		h.handleSetup(s, i, false)
	}
}

// handleUnlinkPlayer removes whichever Discord account claimed a gamertag, so its owner can link it.
func (h *SetupHandler) handleUnlinkPlayer(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if h.unlinker == nil || h.guilds == nil {
		respondEphemeral(s, i, ReplyIsUnavailable("Unlinking"))
		return
	}
	name := strings.TrimSpace(optionString(i.ApplicationCommandData().Options[0], "player"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, guildRowID, err := h.guilds.GetGuild(ctx, i.GuildID)
	if err != nil || guildRowID == 0 {
		respondEphemeral(s, i, ReplyNotSetUp)
		return
	}
	discordUserID, err := h.unlinker.UnlinkPlayer(ctx, guildRowID, name)
	switch {
	case errors.Is(err, linking.ErrPlayerNotFound):
		respondEphemeral(s, i, "No player called **"+presentation.EscapeMarkdown(name)+"** has been seen on this Discord's servers. Check the spelling.")
	case errors.Is(err, linking.ErrAmbiguousPlayer):
		respondEphemeral(s, i, ReplyUnlinkSharedName(name))
	case errors.Is(err, linking.ErrPlayerNotLinked):
		respondEphemeral(s, i, "**"+presentation.EscapeMarkdown(name)+"** isn't linked to anyone.")
	case err != nil:
		respondEphemeral(s, i, ReplyCouldNot("unlink that player"))
	default:
		slog.Info("component=discord", "msg", "player unlinked by staff", "guild_id", i.GuildID, "by", i.Member.User.ID, "unlinked_discord_id", discordUserID)
		respondPrivate(s, i, &discordgo.InteractionResponseData{
			Content:         "✅ Unlinked **" + presentation.EscapeMarkdown(name) + "** from <@" + discordUserID + ">. The gamertag's owner can link it now. Remove the Verified role from that member if they shouldn't keep it.",
			AllowedMentions: &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}},
		})
	}
}

// ReplyUnlinkSharedName answers /setup unlink-player when more than one linked player carries
// the name: none was chosen, so nothing changed.
func ReplyUnlinkSharedName(name string) string {
	return "More than one linked player is called **" + presentation.EscapeMarkdown(name) + "**, so nothing was unlinked. I can't tell which one you mean from the name alone."
}

// handleVerifiedRole stores the Discord role ID auto-assigned when a /link
// request is verified.
func (h *SetupHandler) handleVerifiedRole(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if !isAdmin(s, i) {
		respondEphemeral(s, i, ReplyNeedsPermission("run `/setup`"))
		return
	}
	roleID := strings.TrimSpace(optionString(i.ApplicationCommandData().Options[0], "role_id"))
	if roleID == "" {
		respondEphemeral(s, i, "role_id is required.")
		return
	}
	setup, err := h.manager.store.Get(i.GuildID)
	if err != nil {
		respondEphemeral(s, i, ReplyCouldNot("load the configuration"))
		return
	}
	if setup == nil {
		setup = &GuildSetup{GuildID: i.GuildID}
	}
	setup.VerifiedRoleID = roleID
	if err := h.manager.store.Save(*setup); err != nil {
		respondEphemeral(s, i, ReplyCouldNot("save the verified role"))
		return
	}
	respondEphemeral(s, i, "✅ Verified role set. It will be assigned automatically when a /link request is verified.")
}

// One Discord guild can have many linked installations. Each performs scoped route
// verification and persistence. The prior 90-second deadline timed out in production
// after 9-10 installations, even though channel creation had succeeded. Keep this
// bounded well below Discord's 15-minute interaction response token lifetime.
const setupLayoutTimeout = 5 * time.Minute

// handleSetup defers the interaction immediately so Discord's ~3 second ack
// window can never expire while EnsureConfigured does Discord/DB work; the
// result is delivered later via an edit to the deferred response.
func (h *SetupHandler) handleSetup(s *discordgo.Session, i *discordgo.InteractionCreate, repair bool) {
	action := "run"
	if repair {
		action = "repair"
	}
	slog.Info("component=setup", "action", action, "stage", "received", "guild_id", i.GuildID)

	if !deferEphemeral(s, i) {
		slog.Warn("component=setup", "action", action, "stage", "deferred", "error_class", "discord_unavailable")
		return
	}
	slog.Info("component=setup", "action", action, "stage", "deferred", "guild_id", i.GuildID)

	if h.layout == nil {
		h.editEphemeral(s, i, "Channel setup is unavailable right now. Try again later or use Setup on the Champion website.")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), setupLayoutTimeout)
	defer cancel()
	// The whole layout (every installation) completes before anything is rendered: the reply is
	// built once, from the final, channel-ID-deduplicated result.
	result, err := h.layout(ctx, i.GuildID)
	if err != nil {
		// A guild-wide run can complete several installations and create/reuse
		// real channels before an interruption. Never discard that progress or
		// present a generic all-failed response for a partially applied layout.
		if result.Installations > 0 {
			h.editEphemeralEmbed(s, i, SetupLayoutPartialEmbed(result, repair, errors.Is(err, context.DeadlineExceeded)))
		} else {
			h.editEphemeral(s, i, setupErrorMessage(err))
		}
	} else {
		h.editEphemeralEmbed(s, i, SetupLayoutEmbed(result, repair))
	}
	slog.Info("component=setup", "action", action, "stage", "completed", "guild_id", i.GuildID, "installations", result.Installations,
		"error_kind", setupErrorKind(err),
		"channels", len(result.Channels()), "created", result.Count(SetupChannelCreated), "reused", result.Count(SetupChannelReused),
		"updated", result.Count(SetupChannelUpdated), "failed", len(result.FailedSystems()), "legacy", result.LegacyChannels(), "error", err != nil)
}

// setupErrorKind makes the operational failure visible without logging secrets.
func setupErrorKind(err error) string {
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, ErrMissingManageChannels):
		return "missing_manage_channels"
	default:
		return "layout_error"
	}
}

// editEphemeralEmbed replaces a deferred ephemeral response with one embed.
func (h *SetupHandler) editEphemeralEmbed(s *discordgo.Session, i *discordgo.InteractionCreate, embed *discordgo.MessageEmbed) {
	empty := ""
	embeds := []*discordgo.MessageEmbed{embed}
	if err := editDeferred(s, i, &discordgo.WebhookEdit{Content: &empty, Embeds: &embeds}); err != nil {
		slog.Warn("component=setup", "msg", "response edit failed", "err", err.Error())
	}
}

// editEphemeral edits a previously deferred ephemeral interaction response.
func (h *SetupHandler) editEphemeral(s *discordgo.Session, i *discordgo.InteractionCreate, content string) {
	if err := editDeferred(s, i, &discordgo.WebhookEdit{Content: &content}); err != nil {
		slog.Warn("component=setup", "msg", "response edit failed", "err", err.Error())
	}
}

// syncWelcomeChannel is kept for the welcome system's own configuration.
func (h *SetupHandler) syncWelcomeChannel(discordGuildID, channelID string) {
	if h == nil || h.guilds == nil || h.welcomeRepo == nil || channelID == "" {
		return
	}
	_, guildID, err := h.guilds.GetGuild(context.Background(), discordGuildID)
	if err != nil || guildID == 0 {
		return
	}
	cfg, err := h.welcomeRepo.Get(context.Background(), guildID)
	if err != nil || cfg == nil {
		cfg = &repository.WelcomeConfig{GuildID: guildID, Enabled: true}
	}
	if cfg.ChannelID == channelID {
		return
	}
	cfg.ChannelID = channelID
	if err := h.welcomeRepo.Upsert(context.Background(), *cfg); err != nil {
		slog.Warn("component=discord", "msg", "welcome channel persistence sync failed", "guild_id", discordGuildID, "error_class", "database_unavailable", "err", err.Error())
	}
}

func (h *SetupHandler) handleStatus(s *discordgo.Session, i *discordgo.InteractionCreate) {
	setup, err := h.manager.store.Get(i.GuildID)
	if err != nil || setup == nil {
		respondEphemeral(s, i, ReplyNotSetUp)
		return
	}

	mark := func(id string) string {
		if id != "" {
			return "✅"
		}
		return "❌"
	}
	msg := fmt.Sprintf(
		"🏆 **Champion Killfeed Status**\n\n"+
			"Category: %s\nWelcome: %s\nKillfeed: %s\nOnline Players: %s\nServer Status: %s\nLeaderboards: %s\nPlayer Stats: %s\nLink Username: %s\nADM Monitor: %s\nDeath Feed: %s\nVerified Role: %s\n",
		mark(setup.CategoryID),
		mark(setup.WelcomeChannelID),
		mark(setup.KillfeedChannelID),
		mark(setup.OnlinePlayersChannelID),
		mark(setup.ServerStatusChannelID),
		mark(setup.LeaderboardsChannelID),
		mark(setup.PlayerStatsChannelID),
		mark(setup.LinkPanelChannelID),
		mark(setup.ADMMonitorChannelID),
		mark(setup.DeathChannelID),
		mark(setup.VerifiedRoleID),
	)
	respondEphemeral(s, i, msg)
}

// handleReset requires an explicit confirmation button click before any deletion.
// Without a confirmed interaction, nothing is removed.
func (h *SetupHandler) handleReset(s *discordgo.Session, i *discordgo.InteractionCreate) {
	respondPrivate(s, i, &discordgo.InteractionResponseData{
		Content: "⚠️ **Reset Champion Killfeed?**\nThis will remove the bot-created Champion Killfeed configuration.",
		Components: []discordgo.MessageComponent{
			discordgo.ActionsRow{Components: []discordgo.MessageComponent{
				discordgo.Button{Label: "Confirm", Style: discordgo.DangerButton, CustomID: "champion_reset_confirm"},
				discordgo.Button{Label: "Cancel", Style: discordgo.SecondaryButton, CustomID: "champion_reset_cancel"},
			}},
		},
	})
}

// HandleResetConfirm processes the reset confirmation button. Only a confirmed
// click removes the stored configuration.
func (h *SetupHandler) HandleResetConfirm(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if i == nil || i.GuildID == "" {
		return
	}
	if !isAdmin(s, i) {
		respondEphemeral(s, i, ReplyNeedsManageServer)
		return
	}
	customID := i.MessageComponentData().CustomID
	if customID == "champion_reset_cancel" {
		respondEphemeral(s, i, "Reset cancelled.")
		return
	}
	if customID != "champion_reset_confirm" {
		return
	}
	if err := h.manager.store.Delete(i.GuildID); err != nil {
		respondEphemeral(s, i, ReplyCouldNotBecause("reset the configuration", err.Error()))
		return
	}
	slog.Info("component=discord", "msg", "setup reset confirmed", "guild_id", i.GuildID)
	respondEphemeral(s, i, "✅ Champion Killfeed configuration cleared. Run `/setup` to reconfigure.")
}

// isAdmin reports whether the invoking member has Administrator or Manage Server.
func isAdmin(s *discordgo.Session, i *discordgo.InteractionCreate) bool {
	if i.Member != nil && i.Member.Permissions&adminPerms != 0 {
		return true
	}
	if championAdminMember(i) {
		return true
	}
	// Discord sends the member's permissions in this channel with every guild
	// interaction, so a member who has any is simply not an admin. Only when
	// they are missing altogether is Discord asked (which can take requests).
	if i.Member == nil || i.Member.User == nil || i.Member.Permissions != 0 || i.GuildID == "" || s == nil {
		return false
	}
	perms, err := s.UserChannelPermissions(i.Member.User.ID, i.ChannelID)
	if err != nil {
		return false
	}
	return perms&adminPerms != 0
}

func respondEphemeral(s *discordgo.Session, i *discordgo.InteractionCreate, content string) {
	respondPrivate(s, i, &discordgo.InteractionResponseData{Content: content})
}

// RespondEphemeral is the exported ephemeral response helper for app-level routing.
func RespondEphemeral(s *discordgo.Session, i *discordgo.InteractionCreate, content string) {
	respondEphemeral(s, i, content)
}
