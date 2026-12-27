package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/support"
)

// /ticket (docs/SUPPORT_TICKETS.md "Opening a ticket in Discord"). It has no rules of its own: the
// servers offered are the website's list of servers the player is linked and was seen on, and the
// ticket goes through the same support.Service.Open.

const (
	ticketTextOff      = "Support tickets are off on this Discord server."
	ticketTextLink     = "Link your gamertag with `/link` first, then use `/ticket` again."
	ticketTextNotSeen  = "You can open a ticket for a server you have played on. No server here that takes tickets has seen you play yet."
	ticketTextNotThis  = "You can't open a ticket for that server. Use `/ticket` again."
	ticketTextOnlyHere = "Use `/ticket` in the Discord server you need help with."
)

// registerTicketCommand registers /ticket and routes its menu, buttons and form.
func (a *App) registerTicketCommand(commands discord.CommandRegistrar) {
	if a.Support == nil || a.supportRepo == nil || a.SaaSPlayer == nil || a.Discord == nil || a.Config.DiscordGuildID == "" {
		return
	}
	if err := discord.RegisterTicketCommand(commands, a.Config.DiscordGuildID); err != nil {
		slog.Warn("component=discord", "msg", "failed to register ticket command", "err", err.Error())
	} else {
		slog.Info("component=discord", "msg", "ticket command queued")
	}
	a.routeTicketCommand(a.Discord.Interactions())
}

func (a *App) routeTicketCommand(routes *discord.InteractionRouter) {
	routes.Command("ticket", discord.AckPrivate, a.HandleTicketInteraction)
	routes.ComponentPrefix(discord.TicketPrefix, discord.AckUpdate, a.HandleTicketInteraction)
	// The button of the public support channel starts the same flow, in a private answer.
	routes.Component(discord.TicketOpenButtonID, discord.AckPrivate, a.HandleTicketInteraction)
	// A topic opens a form, which Discord cannot defer.
	routes.ComponentPrefix(discord.TicketTopicPrefix, discord.AckSelf, a.HandleTicketInteraction)
	routes.ModalPrefix(discord.TicketPrefix, discord.AckPrivate, a.HandleTicketInteraction)
}

// ticketRefusal is a reason the player is told, not a fault.
type ticketRefusal string

func (e ticketRefusal) Error() string { return string(e) }

// ticketServers are the servers of one Discord server the player may open a ticket on, most recently
// played first. With none, the error is the reason.
func (a *App) ticketServers(ctx context.Context, discordGuildID, userID string) ([]repository.PlayerInstallation, error) {
	guild, err := a.supportRepo.GuildForPlayer(ctx, discordGuildID, userID)
	if err != nil {
		return nil, err
	}
	on := map[int64]bool{}
	for _, serverID := range guild.ServerIDs {
		if a.supportOn(ctx, serverID) {
			on[serverID] = true
		}
	}
	if len(on) == 0 {
		return nil, ticketRefusal(ticketTextOff)
	}
	if !guild.Linked {
		return nil, ticketRefusal(discord.ReplyNotLinked(ticketTextLink))
	}
	played, err := a.SaaSPlayer.ListForDiscordUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	var out []repository.PlayerInstallation
	for _, p := range played {
		if p.GuildID == guild.GuildRowID && on[p.ServerID] {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil, ticketRefusal(ticketTextNotSeen)
	}
	return out, nil
}

// ticketServer is ticketServers narrowed to one installation, for an id that came from Discord.
func (a *App) ticketServer(ctx context.Context, discordGuildID, userID string, installationID int64) (repository.PlayerInstallation, error) {
	servers, err := a.ticketServers(ctx, discordGuildID, userID)
	if err != nil {
		return repository.PlayerInstallation{}, err
	}
	for _, s := range servers {
		if s.InstallationID == installationID {
			return s, nil
		}
	}
	return repository.PlayerInstallation{}, ticketRefusal(ticketTextNotThis)
}

func ticketServerView(p repository.PlayerInstallation) discord.TicketServer {
	return discord.TicketServer{InstallationID: p.InstallationID, Name: p.ServerName}
}

func ticketStart(servers []repository.PlayerInstallation) *discordgo.InteractionResponseData {
	if len(servers) == 1 {
		return discord.BuildTicketTopics(ticketServerView(servers[0]))
	}
	views := make([]discord.TicketServer, 0, len(servers))
	for _, s := range servers {
		views = append(views, ticketServerView(s))
	}
	return discord.BuildTicketServerMenu(views)
}

// openTicketFromDiscord opens the ticket of a submitted form. The interaction id is the client key,
// so the same submit handled twice is one ticket.
func (a *App) openTicketFromDiscord(ctx context.Context, discordGuildID, userID, interactionID string, installationID int64, topic, subject, message string) (repository.SupportTicket, error) {
	server, err := a.ticketServer(ctx, discordGuildID, userID, installationID)
	if err != nil {
		return repository.SupportTicket{}, err
	}
	scope := repository.SupportScope{OrganizationID: server.OrganizationID, InstallationID: server.InstallationID}
	player := repository.SupportPlayer{PlayerID: server.PlayerID, DiscordID: userID}
	t, created, err := a.Support.Open(ctx, scope, player, true, // ticketServer lists only servers with the switch on
		support.OpenRequest{Category: topic, Subject: subject, Message: message, Via: support.ViaDiscord, ClientKey: "discord:" + interactionID})
	if err != nil {
		return t, err
	}
	if created {
		supportCall{scope: scope, player: &player, actor: support.Actor{DiscordID: userID, Player: &player, Via: support.ViaDiscord}}.audit("support_ticket_opened", t)
		a.supportDesk.Load().wake()
	}
	return t, nil
}

func ticketOpenedText(t repository.SupportTicket, siteURL string) string {
	text := fmt.Sprintf("✅ Ticket #%d is open. ", t.ID)
	if t.DiscordChannelID != nil {
		text += "Follow it in <#" + *t.DiscordChannelID + ">."
	} else {
		text += "Its private channel appears here soon, and you are pinged in it."
	}
	if url := discord.SupportTicketURL(siteURL, t.ID); url != "" {
		text += fmt.Sprintf("\n[Open it on the website](%s)", url)
	}
	return text
}

// ticketFailure is what the player reads when a ticket was not opened; "" is an internal fault.
func ticketFailure(err error) string {
	var refusal ticketRefusal
	var invalid support.InvalidError
	switch {
	case errors.As(err, &refusal):
		return refusal.Error()
	case errors.As(err, &invalid):
		return fmt.Sprintf("Nothing was opened. The subject needs %d to %d characters and the message 1 to %d.", support.MinSubject, support.MaxSubject, support.MaxOpeningMessage)
	case errors.Is(err, support.ErrDisabled):
		return ticketTextOff
	case errors.Is(err, repository.ErrSupportTooManyOpen):
		return fmt.Sprintf("You already have %d open tickets on this server. Close one first.", repository.SupportMaxOpenPerPlayer)
	case errors.Is(err, repository.ErrSupportTooManyNew):
		return fmt.Sprintf("You can open %d tickets in 24 hours on this server. Try again later.", repository.SupportMaxNewPerDay)
	}
	return supportReplyFailure(err)
}

// HandleTicketInteraction handles /ticket, the "Open support" button, the server menu, its topic buttons and its form.
func (a *App) HandleTicketInteraction(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if i == nil || a.Support == nil || a.supportRepo == nil || a.SaaSPlayer == nil {
		return
	}
	if i.GuildID == "" || i.Member == nil || i.Member.User == nil {
		discord.RespondEphemeral(s, i, ticketTextOnlyHere)
		return
	}
	userID := i.Member.User.ID
	if i.Type == discordgo.InteractionMessageComponent {
		if installationID, topic, ok := discord.ParseTicketID(i.MessageComponentData().CustomID, discord.TicketTopicPrefix); ok {
			// The form must be the first answer, so the player is checked when it is submitted.
			_ = discord.RespondModal(s, i, discord.BuildTicketForm(installationID, topic, support.MinSubject, support.MaxSubject, support.MaxOpeningMessage))
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), economyTimeout)
	defer cancel()
	failure := func(err error) string {
		if text := ticketFailure(err); text != "" {
			return text
		}
		slog.Warn("component=support_discord", "event", "ticket_command_failed", "err", err.Error())
		return discord.ReplyTryAgain
	}
	start := i.Type == discordgo.InteractionApplicationCommand ||
		(i.Type == discordgo.InteractionMessageComponent && i.MessageComponentData().CustomID == discord.TicketOpenButtonID)
	switch {
	case start:
		servers, err := a.ticketServers(ctx, i.GuildID, userID)
		if err != nil {
			discord.RespondEphemeral(s, i, failure(err))
			return
		}
		discord.RespondPrivate(s, i, ticketStart(servers))
	case i.Type == discordgo.InteractionMessageComponent:
		// The player's own private message is replaced: by the topics, or by the reason.
		data := i.MessageComponentData()
		text := discord.ReplyButtonExpired
		if data.CustomID == discord.TicketServerMenuID && len(data.Values) == 1 {
			id, _ := strconv.ParseInt(data.Values[0], 10, 64)
			server, err := a.ticketServer(ctx, i.GuildID, userID, id)
			if err == nil {
				discord.RespondUpdate(s, i, discord.BuildTicketTopics(ticketServerView(server)))
				return
			}
			text = failure(err)
		}
		discord.RespondUpdate(s, i, &discordgo.InteractionResponseData{Content: text, Components: []discordgo.MessageComponent{}})
	case i.Type == discordgo.InteractionModalSubmit:
		data := i.ModalSubmitData()
		installationID, topic, ok := discord.ParseTicketID(data.CustomID, discord.TicketFormPrefix)
		if !ok {
			discord.RespondEphemeral(s, i, discord.ReplyButtonExpired)
			return
		}
		subject, message := discord.TicketFormValues(data)
		t, err := a.openTicketFromDiscord(ctx, i.GuildID, userID, i.ID, installationID, topic, subject, message)
		if err != nil {
			discord.RespondEphemeral(s, i, failure(err))
			return
		}
		discord.RespondEphemeral(s, i, ticketOpenedText(t, a.siteURL()))
	}
}
