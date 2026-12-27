package discord

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/presentation"
)

// /ticket: a player opens a general support ticket without visiting the website
// (docs/SUPPORT_TICKETS.md "Opening a ticket in Discord"). The command answers with a private message
// of topic buttons, after a server menu when more than one server takes tickets; a topic opens the
// form. The ids carry the installation and the topic. They prove nothing: the app checks the player
// again when the form is submitted.

const (
	TicketCommandName = "ticket"

	// TicketPrefix starts every id below. TicketTopicPrefix is a topic button, which opens a form.
	TicketPrefix       = "champion:ticket:"
	TicketServerMenuID = TicketPrefix + "server"
	TicketTopicPrefix  = TicketPrefix + "topic:"
	TicketFormPrefix   = TicketPrefix + "form:"

	ticketSubjectInputID = "subject"
	ticketMessageInputID = "message"
	// ticketMenuMax is how many options a Discord select menu holds.
	ticketMenuMax = 25
)

// ticketTopics is the button order. Labels are supportCategoryLabels.
var ticketTopics = []string{"ACCOUNT", "POINTS", "GAMEPLAY", "REPORT_PLAYER", "BUG", "OTHER"}

const ticketOrderHint = "Problem with a Shop order? Use **Issue with order** on that order's message instead."

// RegisterTicketCommand registers /ticket.
func RegisterTicketCommand(s CommandRegistrar, guildID string) error {
	appID, err := ApplicationID(s)
	if err != nil {
		return err
	}
	_, err = s.ApplicationCommandCreate(appID, guildID, &discordgo.ApplicationCommand{
		Name: TicketCommandName, Description: "Open a private support ticket with this server's staff",
	})
	return err
}

// TicketServer is one server the player may open a ticket on.
type TicketServer struct {
	InstallationID int64
	Name           string
}

func ticketServerName(s TicketServer) string {
	if name := strings.TrimSpace(s.Name); name != "" {
		return name
	}
	return fmt.Sprintf("Server #%d", s.InstallationID)
}

// BuildTicketServerMenu asks which server the ticket is about.
func BuildTicketServerMenu(servers []TicketServer) *discordgo.InteractionResponseData {
	content := "**Open a support ticket**\nWhich server is it about?"
	if len(servers) > ticketMenuMax {
		servers = servers[:ticketMenuMax]
		content += fmt.Sprintf("\nThese are the %d you played on last. For another one, open the ticket on the website.", ticketMenuMax)
	}
	options := make([]discordgo.SelectMenuOption, 0, len(servers))
	for _, s := range servers {
		options = append(options, discordgo.SelectMenuOption{Label: shopTruncate(ticketServerName(s), 100), Value: strconv.FormatInt(s.InstallationID, 10)})
	}
	return &discordgo.InteractionResponseData{
		Content: content, AllowedMentions: &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}},
		Components: []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.SelectMenu{MenuType: discordgo.StringSelectMenu, CustomID: TicketServerMenuID, Placeholder: "Choose a server", Options: options},
		}}},
	}
}

// BuildTicketTopics asks what the ticket is about. Buttons, not a menu: a player who closes the form
// can press the same one again.
func BuildTicketTopics(server TicketServer) *discordgo.InteractionResponseData {
	var rows []discordgo.MessageComponent
	var row []discordgo.MessageComponent
	for _, topic := range ticketTopics {
		row = append(row, discordgo.Button{Label: supportCategoryLabels[topic], Style: discordgo.SecondaryButton,
			CustomID: fmt.Sprintf("%s%d:%s", TicketTopicPrefix, server.InstallationID, topic)})
		if len(row) == 3 {
			rows, row = append(rows, discordgo.ActionsRow{Components: row}), nil
		}
	}
	return &discordgo.InteractionResponseData{
		Content: fmt.Sprintf("**Open a support ticket for %s**\nWhat is it about? Only you and staff can read it.\n\n%s",
			presentation.EscapeMarkdown(shopTruncate(ticketServerName(server), 100)), ticketOrderHint),
		AllowedMentions: &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}}, Components: rows,
	}
}

// ParseTicketID reads the installation and topic of a topic button or form id with that prefix.
func ParseTicketID(customID, prefix string) (installationID int64, topic string, ok bool) {
	rest, found := strings.CutPrefix(customID, prefix)
	if !found {
		return 0, "", false
	}
	raw, topic, _ := strings.Cut(rest, ":")
	id, err := strconv.ParseInt(raw, 10, 64)
	if _, known := supportCategoryLabels[topic]; err != nil || id <= 0 || !known {
		return 0, "", false
	}
	return id, topic, true
}

// BuildTicketForm is the form behind a topic button.
func BuildTicketForm(installationID int64, topic string, minSubject, maxSubject, maxMessage int) *discordgo.InteractionResponseData {
	input := func(in discordgo.TextInput) discordgo.MessageComponent {
		in.Required = true
		return discordgo.ActionsRow{Components: []discordgo.MessageComponent{in}}
	}
	return &discordgo.InteractionResponseData{
		CustomID: fmt.Sprintf("%s%d:%s", TicketFormPrefix, installationID, topic),
		Title:    "Support ticket: " + supportCategoryLabels[topic],
		Components: []discordgo.MessageComponent{
			input(discordgo.TextInput{CustomID: ticketSubjectInputID, Label: "Subject", Style: discordgo.TextInputShort, MinLength: minSubject, MaxLength: maxSubject}),
			input(discordgo.TextInput{CustomID: ticketMessageInputID, Label: "What happened?", Style: discordgo.TextInputParagraph, MinLength: 1, MaxLength: maxMessage}),
		},
	}
}

// TicketFormValues reads a submitted ticket form.
func TicketFormValues(data discordgo.ModalSubmitInteractionData) (subject, message string) {
	return modalValue(data, ticketSubjectInputID), modalValue(data, ticketMessageInputID)
}

// SupportTicketURL is a player's ticket on the website ("" without a site).
func SupportTicketURL(siteURL string, ticketID int64) string {
	if siteURL == "" {
		return ""
	}
	return fmt.Sprintf("%s/dashboard/player/support/%d", strings.TrimRight(siteURL, "/"), ticketID)
}
