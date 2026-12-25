package discord

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/admin"
	"github.com/yourname/dayz-killfeed/internal/linking"
	"github.com/yourname/dayz-killfeed/internal/presentation"
)

// linkApprover is the narrow surface admin_commands.go needs from
// linking.LinkVerificationService, for the /admin verify-link fallback.
type linkApprover interface {
	ApproveManually(ctx context.Context, guildID int64, playerName string) (discordUserID string, err error)
}

// pendingLinkChooser is the part of linking.LinkVerificationService that /admin verify-link needs
// when the name matches more than one pending request: list them, then approve exactly one.
type pendingLinkChooser interface {
	PendingLinksByPlayerName(ctx context.Context, guildID int64, playerName string) ([]linking.PendingLink, error)
	ApprovePending(ctx context.Context, guildID int64, discordUserID string, playerID int64) error
}

type AdminCommandHandler struct {
	service *admin.Service
	links   linkApprover
	guilds  GuildStore
	// choices asks which pending request is meant when the name matches several (player_choice.go).
	choices *PlayerChoices
}

// NewAdminCommandHandler creates the handler. Pass a linkApprover (typically
// *linking.LinkVerificationService) and a GuildStore as extras to enable
// /admin verify-link; without them that subcommand reports unavailable.
func NewAdminCommandHandler(s *admin.Service, extras ...any) *AdminCommandHandler {
	h := &AdminCommandHandler{service: s}
	for _, extra := range extras {
		if v, ok := extra.(linkApprover); ok {
			h.links = v
		}
		if v, ok := extra.(GuildStore); ok {
			h.guilds = v
		}
		if v, ok := extra.(*PlayerChoices); ok {
			h.choices = v
		}
	}
	return h
}
func RegisterAdminCommands(session CommandRegistrar, guildID string) error {
	applicationID, err := ApplicationID(session)
	if err != nil {
		return err
	}
	// No default-member permission (admin_gate.go): isAdminInteraction decides.
	cmd := &discordgo.ApplicationCommand{Name: "admin", Description: "Champion operations and diagnostics", Options: []*discordgo.ApplicationCommandOption{{Name: "status", Description: "Show system status", Type: discordgo.ApplicationCommandOptionSubCommand}, {Name: "diagnostics", Description: "Show sanitized diagnostics", Type: discordgo.ApplicationCommandOptionSubCommand}, {Name: "link-diagnostics", Description: "Show account-link readiness", Type: discordgo.ApplicationCommandOptionSubCommand}, {Name: "presence-diagnostics", Description: "Show live presence and voice counter state", Type: discordgo.ApplicationCommandOptionSubCommand}, {Name: "pipeline-diagnostics", Description: "Show live pipeline state", Type: discordgo.ApplicationCommandOptionSubCommand}, {Name: "pipeline-reset-diagnostics", Description: "Does nothing: pipeline diagnostics are not cleared (use pipeline-diagnostics)", Type: discordgo.ApplicationCommandOptionSubCommand}, {Name: "leaderboard-refresh", Description: "Manually refresh the public leaderboard panel", Type: discordgo.ApplicationCommandOptionSubCommand}, {Name: "adm-source-scan", Description: "Scan live Nitrado ADM candidates for the actual actively-written source", Type: discordgo.ApplicationCommandOptionSubCommand}, {Name: "pipeline", Description: "Show kill pipeline state", Type: discordgo.ApplicationCommandOptionSubCommand}, {Name: "workers", Description: "Show worker state", Type: discordgo.ApplicationCommandOptionSubCommand}, {Name: "permissions", Description: "Show Discord permission state", Type: discordgo.ApplicationCommandOptionSubCommand}, {Name: "health", Description: "Show component health", Type: discordgo.ApplicationCommandOptionSubCommand}, {Name: "logs", Description: "Show recent operational state", Type: discordgo.ApplicationCommandOptionSubCommand}, {Name: "checkpoint", Description: "Show checkpoint state", Type: discordgo.ApplicationCommandOptionSubCommand}, {Name: "resync", Description: "Does nothing: no runtime refresh is started (use leaderboard-refresh)", Type: discordgo.ApplicationCommandOptionSubCommand}, {Name: "verify-link", Description: "Manually verify a pending /link request (fallback when ADM verification can't complete)", Type: discordgo.ApplicationCommandOptionSubCommand, Options: []*discordgo.ApplicationCommandOption{{Name: "username", Description: "PlayStation username from the pending /link request", Type: discordgo.ApplicationCommandOptionString, Required: true}}}}}
	_, err = session.ApplicationCommandCreate(applicationID, guildID, cmd)
	return err
}
func (h *AdminCommandHandler) Handle(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if h == nil || h.service == nil || i == nil {
		respondEphemeral(s, i, ReplyAreUnavailable("Admin diagnostics"))
		return
	}
	if !isAdminInteraction(i) {
		respondEphemeral(s, i, ReplyNeedsManageServer)
		return
	}
	if len(i.ApplicationCommandData().Options) > 0 && i.ApplicationCommandData().Options[0].Name == "adm-source-scan" {
		h.handleADMSourceScan(s, i)
		return
	}
	if len(i.ApplicationCommandData().Options) > 0 && i.ApplicationCommandData().Options[0].Name == "verify-link" {
		h.handleVerifyLink(s, i)
		return
	}
	// Each subcommand builds only the diagnostics it shows: the link, presence
	// and pipeline sections query the database and Discord, so they reply
	// "thinking..." first.
	sub := ""
	if len(i.ApplicationCommandData().Options) > 0 {
		sub = i.ApplicationCommandData().Options[0].Name
	}
	switch sub {
	// resync and pipeline-reset-diagnostics are registered but start nothing:
	// there is no refresh or reset operation behind them. The replies say so
	// and name the commands that do work, rather than claim an action.
	case "resync":
		respondEphemeral(s, i, "🏆 **Resync**\nNothing was refreshed: this command does not start a runtime refresh. History and checkpoints are unchanged.\nUse `/admin pipeline-diagnostics` to see the live pipeline, or `/admin leaderboard-refresh` to refresh the leaderboard panel.")
		return
	case "pipeline-reset-diagnostics":
		respondEphemeral(s, i, "Nothing was reset: this command does not clear pipeline diagnostics.\nUse `/admin pipeline-diagnostics` to see the live pipeline state.")
		return
	case "leaderboard-refresh":
		deferEphemeral(s, i)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := h.service.RefreshLeaderboard(ctx); err != nil {
			respondEphemeral(s, i, ReplyCouldNotBecause("refresh the leaderboard", err.Error()))
			return
		}
		respondEphemeral(s, i, "✅ Leaderboard refreshed.")
		return
	case "link-diagnostics", "presence-diagnostics", "pipeline-diagnostics":
		deferEphemeral(s, i)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		section := strings.ReplaceAll(sub, "-", "_")
		data := h.service.StatusWith(ctx, section)
		switch sub {
		case "link-diagnostics":
			respondLinkDiagnostics(s, i, data[section])
		case "presence-diagnostics":
			respondPresenceDiagnostics(s, i, data[section])
		default:
			respondPipelineDiagnostics(s, i, data[section])
		}
		return
	}
	data := h.service.StatusWith(context.Background())
	switch sub {
	case "checkpoint":
		runtime, _ := data["runtime"].(map[string]any)
		respondEphemeral(s, i, checkpointReply(runtime))
		return
	case "workers":
		respondEphemeral(s, i, fmt.Sprintf("⚙️ **Champion workers**\n%v", data["workers"]))
		return
	}
	runtime, _ := data["runtime"].(map[string]any)
	var b strings.Builder
	b.WriteString("🏆 **Champion system status**\n\n")
	if runtime != nil {
		fmt.Fprintf(&b, "Database: %v\nDiscord: %v\nNitrado: %v\nADM: %v\nOnline Players: %v\nPersistence Queue: %v\n", runtime["database_connected"], runtime["discord_connected"], runtime["nitrado_authenticated"], runtime["log_source_found"], runtime["online_players"], persistenceQueueText(runtime))
	}
	respondEphemeral(s, i, b.String())
}

// checkpointReply is the /admin checkpoint answer. The loaded flag and offset
// are shown only when the selected server's worker reported them; otherwise
// they are "unavailable" with the reason, never the zero values of an unset
// field.
func checkpointReply(runtime map[string]any) string {
	var b strings.Builder
	b.WriteString("📍 **Checkpoint**\n")
	if available, _ := runtime[admin.KeyCheckpointAvailable].(bool); available {
		fmt.Fprintf(&b, "Loaded: %v\nOffset: %v", runtime["checkpoint_loaded"], runtime["checkpoint_offset"])
	} else {
		b.WriteString("Loaded: unavailable\nOffset: unavailable\n")
		switch state, _ := runtime[admin.KeyEvidenceWorkerState].(string); state {
		case admin.WorkerRunning:
			b.WriteString("The selected server's worker has not read or saved a checkpoint yet.")
		case admin.WorkerRestarting:
			b.WriteString("The selected server's worker is restarting.")
		case admin.WorkerNotRunning:
			b.WriteString("No worker is running for the selected server.")
		case admin.WorkerNotSelected:
			b.WriteString("No game server is selected.")
		case admin.WorkerSelectionUnknown:
			b.WriteString("The selected game server could not be read.")
		default:
			b.WriteString("No worker reports a checkpoint to this status.")
		}
	}
	if id, _ := runtime[admin.KeyEvidenceServerID].(int64); id > 0 {
		fmt.Fprintf(&b, "\nServer: %d", id)
	}
	return b.String()
}

// persistenceQueueText is the queue depth of the selected server's worker, or
// "unavailable" (with the reason when known). An unreported depth is never
// shown as 0.
func persistenceQueueText(runtime map[string]any) string {
	if available, _ := runtime[admin.KeyPersistenceQueueAvailable].(bool); available {
		return fmt.Sprint(runtime["persistence_queue_depth"])
	}
	switch state, _ := runtime[admin.KeyEvidenceWorkerState].(string); state {
	case admin.WorkerRunning:
		return "unavailable (worker starting)"
	case admin.WorkerRestarting:
		return "unavailable (worker restarting)"
	case admin.WorkerNotRunning:
		return "unavailable (no running worker)"
	case admin.WorkerNotSelected:
		return "unavailable (no server selected)"
	case admin.WorkerSelectionUnknown:
		return "unavailable (selected server unknown)"
	}
	return "unavailable"
}

// handleADMSourceScan defers the interaction because the scan waits ~30s
// between discovery rounds to observe real content growth, which exceeds
// Discord's initial interaction ack window.
func (h *AdminCommandHandler) handleADMSourceScan(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if !deferEphemeral(s, i) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	result, err := h.service.RunADMSourceScan(ctx)
	embed := buildADMSourceScanEmbed(result, err)
	_ = editDeferred(s, i, &discordgo.WebhookEdit{Embeds: &[]*discordgo.MessageEmbed{embed}})
}

// handleVerifyLink is the admin fallback for completing a pending /link
// request without the ADM disconnect/reconnect challenge - for when a player
// can't reconnect in time or the ADM pipeline is degraded.
func (h *AdminCommandHandler) handleVerifyLink(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if h.links == nil || h.guilds == nil {
		respondEphemeral(s, i, ReplyIsUnavailable("Manual link verification"))
		return
	}
	username := strings.TrimSpace(optionString(i.ApplicationCommandData().Options[0], "username"))
	if username == "" {
		respondEphemeral(s, i, "username is required.")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, guildID, err := h.guilds.GetGuild(ctx, i.GuildID)
	if err != nil || guildID == 0 {
		respondEphemeral(s, i, ReplyNotSetUp)
		return
	}
	discordUserID, err := h.links.ApproveManually(ctx, guildID, username)
	if err != nil {
		switch {
		case errors.Is(err, linking.ErrAmbiguousPlayer):
			respondPrivate(s, i, h.choosePendingLink(ctx, i, guildID, username))
		case errors.Is(err, linking.ErrPlayerNotFound):
			respondEphemeral(s, i, fmt.Sprintf("No pending /link request found for `%s`.", username))
		default:
			respondEphemeral(s, i, ReplyCouldNot("verify that link"))
		}
		return
	}
	// Name the Discord member the link now belongs to: the pending request is whoever ran /link
	// for that name, which is not always the person who asked the admin.
	respondEphemeral(s, i, fmt.Sprintf("✅ Verified the pending link for `%s` to <@%s>.", username, discordUserID))
}

// choosePendingLink answers /admin verify-link for a name that more than one pending request
// carries. Nothing is verified here: the reply is a menu of the requests, and one is approved
// only after the admin picks it and it is found still pending for the same member and player.
func (h *AdminCommandHandler) choosePendingLink(ctx context.Context, i *discordgo.InteractionCreate, guildID int64, username string) *discordgo.InteractionResponseData {
	refuse := &discordgo.InteractionResponseData{Content: fmt.Sprintf("More than one pending /link request matches `%s`. Nothing was verified. Ask each member to cancel and link again, one at a time.", username)}
	chooser, ok := h.links.(pendingLinkChooser)
	if !ok || h.choices == nil {
		return refuse
	}
	pending, err := chooser.PendingLinksByPlayerName(ctx, guildID, username)
	if err != nil || len(pending) < 2 || len(pending) > playerChoiceMax {
		if err == nil && len(pending) < 2 {
			// It changed between the two reads: the admin runs the command again.
			return &discordgo.InteractionResponseData{Content: "The pending requests for that name just changed. Nothing was verified. Run the command again."}
		}
		return refuse
	}
	member := map[int64]string{}
	options := make([]choiceOption, 0, len(pending))
	for _, p := range pending {
		member[p.PlayerID] = p.DiscordUserID
		seenText, seenLine := "player never seen", "player never seen"
		if p.LastSeenAt != nil {
			seenText = "player last seen " + p.LastSeenAt.UTC().Format("2006-01-02 15:04") + " UTC"
			seenLine = fmt.Sprintf("player last seen <t:%d:R>", p.LastSeenAt.Unix())
		}
		name := sanitizeName(p.PlayerName)
		options = append(options, choiceOption{ID: p.PlayerID, Label: name, Description: seenText + " · requested by member " + p.DiscordUserID,
			Line: fmt.Sprintf("**%s** · %s · requested by <@%s>", name, seenLine, p.DiscordUserID)})
	}
	still := func(ctx context.Context, playerID int64) (bool, error) {
		now, err := chooser.PendingLinksByPlayerName(ctx, guildID, username)
		if err != nil {
			return false, err
		}
		for _, p := range now {
			if p.PlayerID == playerID && p.DiscordUserID == member[playerID] {
				return true, nil
			}
		}
		return false, nil
	}
	run := func(ctx context.Context, playerID int64) string {
		who := member[playerID]
		switch err := chooser.ApprovePending(ctx, guildID, who, playerID); {
		case err == nil:
			return fmt.Sprintf("✅ Verified the pending link for `%s` to <@%s>.", username, who)
		case errors.Is(err, linking.ErrPlayerNotFound):
			return playerChoiceStaleText
		default:
			return ReplyCouldNot("verify that link")
		}
	}
	prompt := fmt.Sprintf("⚠️ **%d pending /link requests match `%s`.** Choose the one to verify:", len(pending), username)
	return h.choices.ask(i, prompt, options, true, still, run)
}

func buildADMSourceScanEmbed(values map[string]any, err error) *discordgo.MessageEmbed {
	embed := presentation.NewChampionEmbed("Live ADM source scan", presentation.InfoSteel)
	if err != nil {
		embed.Fields = append(embed.Fields, presentation.StatusField("Error", err.Error(), false))
		return embed
	}
	add := func(label, key string) {
		if value, ok := values[key]; ok {
			embed.Fields = append(embed.Fields, presentation.StatusField(label, fmt.Sprint(value), true))
		}
	}
	add("Server", "server")
	add("Candidates", "candidates")
	add("Current selected", "current_selected")
	add("Current classification", "current_classification")
	add("Active source", "active_source")
	if before, ok := values["active_size_before"]; ok {
		after := values["active_size_after"]
		embed.Fields = append(embed.Fields, presentation.StatusField("Active source size", fmt.Sprintf("%v -> %v", before, after), true))
	}
	add("Content changed", "content_changed")
	add("New ADM created", "new_adm_created")
	add("Recommendation", "recommendation")
	add("Root cause", "root_cause")
	return embed
}

func respondPipelineDiagnostics(s *discordgo.Session, i *discordgo.InteractionCreate, raw any) {
	values, _ := raw.(map[string]any)
	embed := presentation.NewChampionEmbed("Pipeline diagnostics", presentation.InfoSteel)
	for _, field := range []string{"worker", "server_id", "selected_adm", "newest_adm", "selection_match", "selection_reason", "metadata", "download", "reader", "parser", "persistence", "checkpoint", "presence", "voice", "kill", "source_freshness", "cold_start", "stale_source_probe", "last_failure", "classification", "timeline"} {
		if value, ok := values[field]; ok {
			embed.Fields = append(embed.Fields, presentation.StatusField(presentation.EnumLabel(field), fmt.Sprint(value), false))
		}
	}
	respondPrivate(s, i, &discordgo.InteractionResponseData{Embeds: []*discordgo.MessageEmbed{embed}})
}

func respondPresenceDiagnostics(s *discordgo.Session, i *discordgo.InteractionCreate, raw any) {
	embed := presentation.NewChampionEmbed("Presence diagnostics", presentation.InfoSteel)
	values, _ := raw.(map[string]any)
	add := func(label, key string) {
		if value, ok := values[key]; ok {
			embed.Fields = append(embed.Fields, presentation.StatusField(label, fmt.Sprint(value), true))
		}
	}
	for _, field := range [][2]string{{"Selected server", "selected_server_id"}, {"Selected server resolved", "selected_server_id_resolved"}, {"Worker", "selected_server_worker_found"}, {"Tracker count", "tracker_count"}, {"Tracked entries", "tracked_entries"}, {"Last presence event", "last_presence_event"}, {"Last connect", "last_connect_at"}, {"Last disconnect", "last_disconnect_at"}, {"Last persistence", "last_persistence_result"}, {"Voice counter published", "last_voice_publish_count"}, {"Voice publish result", "last_voice_publish_result"}, {"Discord voice channel", "discord_voice_channel"}, {"Discord voice counter", "discord_voice_counter"}, {"Classification", "classification"}} {
		add(field[0], field[1])
	}
	respondPrivate(s, i, &discordgo.InteractionResponseData{Embeds: []*discordgo.MessageEmbed{embed}})
}

func respondLinkDiagnostics(s *discordgo.Session, i *discordgo.InteractionCreate, raw any) {
	embed := presentation.NewChampionEmbed("Link diagnostics", presentation.InfoSteel)
	values, _ := raw.(map[string]any)
	add := func(label, key string) {
		if value, ok := values[key]; ok {
			embed.Fields = append(embed.Fields, presentation.StatusField(label, fmt.Sprint(value), true))
		}
	}
	add("Database", "database")
	add("Player repository", "player_repository")
	add("Activity repository", "activity_repository")
	add("Selected server", "selected_server")
	add("Observed players", "observed_players")
	add("Last connect persisted", "last_player_connect_persisted")
	add("Last disconnect", "last_player_disconnect")
	add("Presence event", "last_presence_event")
	respondPrivate(s, i, &discordgo.InteractionResponseData{Embeds: []*discordgo.MessageEmbed{embed}})
}
