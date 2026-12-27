package discord

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/presentation"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Discord side of general support tickets (docs/SUPPORT_TICKETS.md): the private channel, the reply
// form and the messages. Nobody types in the channel: the bot does not ask Discord for message
// content, so typed text could never reach the website. Who may answer is decided by the app from
// the ticket, never by a button id.

// Button and form ids. The number after the last colon is the ticket id.
const (
	SupportPrefix = "champion:support:"

	SupportActionReply        = "reply"
	SupportActionReplyModal   = "replymodal"
	SupportActionClose        = "close"
	SupportActionConfirmClose = "closeyes"

	// SupportReplyPrefix is the Reply button, which opens a form.
	SupportReplyPrefix = SupportPrefix + SupportActionReply + ":"

	supportMessageInputID = "message"
	// SupportCategoryName is the category of support channels, apart from the order tickets' one.
	SupportCategoryName = "Support tickets"
	// discordCategoryLimit is how many channels Discord allows in one category.
	discordCategoryLimit = 50
)

// SupportGuildAPI is the slice of Discord support tickets need.
type SupportGuildAPI interface {
	ShopTicketGuildAPI
	ChannelDelete(channelID string) error
}

func supportID(action string, ticketID int64) string {
	return SupportPrefix + action + ":" + strconv.FormatInt(ticketID, 10)
}

// ParseSupportCustomID splits an id into its action and ticket id.
func ParseSupportCustomID(customID string) (action string, ticketID int64, ok bool) {
	rest, found := strings.CutPrefix(customID, SupportPrefix)
	if !found {
		return "", 0, false
	}
	action, raw, _ := strings.Cut(rest, ":")
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return "", 0, false
	}
	switch action {
	case SupportActionReply, SupportActionReplyModal, SupportActionClose, SupportActionConfirmClose:
		return action, id, true
	}
	return "", 0, false
}

func supportButtons(ticketID int64) []discordgo.MessageComponent {
	return []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
		discordgo.Button{Label: "Reply", Style: discordgo.PrimaryButton, CustomID: supportID(SupportActionReply, ticketID)},
		discordgo.Button{Label: "Close ticket", Style: discordgo.SecondaryButton, CustomID: supportID(SupportActionClose, ticketID)},
	}}}
}

// BuildSupportReplyModal is the form behind Reply.
func BuildSupportReplyModal(ticketID int64, maxLength int) *discordgo.InteractionResponseData {
	return &discordgo.InteractionResponseData{
		CustomID: supportID(SupportActionReplyModal, ticketID),
		Title:    fmt.Sprintf("Reply to ticket #%d", ticketID),
		Components: []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.TextInput{CustomID: supportMessageInputID, Label: "Your message", Style: discordgo.TextInputParagraph, Required: true, MinLength: 1, MaxLength: maxLength},
		}}},
	}
}

// SupportModalMessage reads the text of a submitted reply form.
func SupportModalMessage(data discordgo.ModalSubmitInteractionData) string {
	return modalValue(data, supportMessageInputID)
}

// BuildSupportCloseConfirm asks before closing: a closed ticket cannot be reopened.
func BuildSupportCloseConfirm(ticketID int64) *discordgo.InteractionResponseData {
	return &discordgo.InteractionResponseData{
		Content: fmt.Sprintf("Close ticket #%d? It cannot be reopened, and this channel is removed after 24 hours. The conversation stays on the website.", ticketID),
		Components: []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.Button{Label: "Close ticket", Style: discordgo.DangerButton, CustomID: supportID(SupportActionConfirmClose, ticketID)},
		}}},
	}
}

// EnsureSupportCategory returns the category support channels go in: the stored one while it exists,
// one the bot created earlier and could not record, or a new one.
func EnsureSupportCategory(api SupportGuildAPI, guildID, storedID string, setup repository.ShopTicketDiscordSetup) (string, error) {
	channels, err := api.GuildChannels(guildID)
	if err != nil {
		return "", fmt.Errorf("list channels: %w", err)
	}
	stored, named, children := "", "", map[string]int{}
	for _, ch := range channels {
		if ch == nil {
			continue
		}
		children[ch.ParentID]++
		if ch.Type != discordgo.ChannelTypeGuildCategory {
			continue
		}
		if storedID != "" && ch.ID == storedID {
			stored = ch.ID
		}
		if named == "" && ch.Name == SupportCategoryName && madeByBot(ch, api.BotUserID()) {
			named = ch.ID
		}
	}
	id := stored
	if id == "" {
		id = named
	}
	if id != "" {
		if children[id] >= discordCategoryLimit {
			return id, fmt.Errorf("the %s category is full (%d channels)", SupportCategoryName, children[id])
		}
		return id, nil
	}
	cat, err := api.GuildChannelCreateComplex(guildID, discordgo.GuildChannelCreateData{
		Name: SupportCategoryName, Type: discordgo.ChannelTypeGuildCategory, PermissionOverwrites: supportOverwrites(guildID, api.BotUserID(), setup, ""),
	})
	if err != nil {
		return "", fmt.Errorf("create the %s category: %w", SupportCategoryName, err)
	}
	return cat.ID, nil
}

const supportTyping = discordgo.PermissionSendMessages | discordgo.PermissionSendMessagesInThreads |
	discordgo.PermissionCreatePublicThreads | discordgo.PermissionCreatePrivateThreads

// supportOverwrites is the order ticket's private access list with typing turned off for everybody
// but the bot.
func supportOverwrites(guildID, botID string, setup repository.ShopTicketDiscordSetup, playerDiscordID string) []*discordgo.PermissionOverwrite {
	out := shopTicketOverwrites(guildID, botID, setup, playerDiscordID)
	for _, o := range out {
		if o.ID == botID {
			continue
		}
		o.Deny |= supportTyping
		if o.Allow != 0 {
			o.Allow = discordgo.PermissionViewChannel | discordgo.PermissionReadMessageHistory
		}
	}
	return out
}

// CreateSupportChannel creates a ticket's private channel and posts its opening message. A channel
// whose opening message could not be posted is removed again, so the ticket is retried whole.
func CreateSupportChannel(api SupportGuildAPI, job repository.SupportChannelJob, setup repository.ShopTicketDiscordSetup, categoryID, siteURL string) (string, error) {
	t := job.Ticket
	ch, err := api.GuildChannelCreateComplex(job.DiscordGuildID, discordgo.GuildChannelCreateData{
		Name: fmt.Sprintf("support-%d", t.ID), Type: discordgo.ChannelTypeGuildText, Topic: fmt.Sprintf("Support ticket #%d", t.ID),
		ParentID: categoryID, PermissionOverwrites: supportOverwrites(job.DiscordGuildID, api.BotUserID(), setup, t.OpenedByDiscordID),
	})
	if err != nil {
		return "", fmt.Errorf("create support channel: %w", err)
	}
	if _, err := api.ChannelMessageSendComplex(ch.ID, BuildSupportOpening(t, setup, siteURL)); err != nil {
		if derr := api.ChannelDelete(ch.ID); derr != nil {
			// It exists and cannot be removed: keep it, or the retry would add a second one.
			return ch.ID, nil
		}
		return "", fmt.Errorf("post support opening message: %w", err)
	}
	return ch.ID, nil
}

func supportMentions(playerID, staffRoleID string) (string, *discordgo.MessageAllowedMentions) {
	mentions := &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}}
	var who []string
	if isSnowflake(playerID) {
		who = append(who, "<@"+playerID+">")
		mentions.Users = []string{playerID}
	}
	if staffRoleID != "" {
		who = append(who, "<@&"+staffRoleID+">")
		mentions.Roles = []string{staffRoleID}
	}
	return strings.Join(who, " "), mentions
}

func supportText(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

var supportCategoryLabels = map[string]string{
	"ACCOUNT": "Account", "POINTS": "Points", "GAMEPLAY": "Gameplay", "REPORT_PLAYER": "Report a player", "BUG": "Bug", "OTHER": "Something else",
}

// BuildSupportOpening is the first message of a support channel. It pings the player and Staff once.
func BuildSupportOpening(t repository.SupportTicket, setup repository.ShopTicketDiscordSetup, siteURL string) *discordgo.MessageSend {
	content, mentions := supportMentions(t.OpenedByDiscordID, setup.StaffRoleID)
	player := t.PlayerName
	if player == "" {
		player = "Unknown"
	}
	help := "Use Reply to answer. Typing is off here, so the website always shows the whole conversation."
	if url := SupportTicketURL(siteURL, t.ID); url != "" {
		help += fmt.Sprintf("\n[Open it on the website](%s)", url)
	}
	return &discordgo.MessageSend{Content: content, AllowedMentions: mentions, Components: supportButtons(t.ID),
		Embeds: []*discordgo.MessageEmbed{{
			Author: presentation.BrandAuthor("Support"), Title: fmt.Sprintf("🎫 Support ticket #%d", t.ID), Color: presentation.Amber,
			Description: "**" + shopTruncate(supportText(t.Subject), 100) + "**\n\n" + shopTruncate(t.OpeningMessage, 1000),
			Fields: []*discordgo.MessageEmbedField{
				{Name: "About", Value: supportCategoryLabels[supportText(t.Category)], Inline: true},
				{Name: "Player", Value: shopTruncate(player, 100), Inline: true},
				{Name: "Opened", Value: presentation.Timestamp(t.OpenedAt, 'f'), Inline: true},
				{Name: "How to answer", Value: help},
			},
		}}}
}

// BuildSupportMessage is one reply as posted in the channel. It pings only the other side.
func BuildSupportMessage(job repository.SupportPostJob, setup repository.ShopTicketDiscordSetup) *discordgo.MessageSend {
	t, m := job.Ticket, job.Message
	embed := &discordgo.MessageEmbed{Author: presentation.BrandAuthor("Support"), Timestamp: m.CreatedAt.UTC().Format("2006-01-02T15:04:05Z07:00")}
	out := &discordgo.MessageSend{Embeds: []*discordgo.MessageEmbed{embed}, AllowedMentions: &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}}}
	by := ""
	if isSnowflake(m.AuthorDiscordID) {
		by = "\n\n<@" + m.AuthorDiscordID + ">"
	}
	embed.Description = m.Body + by
	switch m.AuthorRole {
	case repository.SupportAuthorSystem:
		embed.Title, embed.Color = fmt.Sprintf("✅ Ticket #%d closed", t.ID), presentation.Green
		embed.Description += "\nThis channel is removed 24 hours after closing. The conversation stays on the website."
		return out
	case repository.SupportAuthorStaff:
		embed.Title, embed.Color = "Staff reply", presentation.Green
		out.Content, out.AllowedMentions = supportMentions(t.OpenedByDiscordID, "")
	default:
		embed.Title, embed.Color = "Player reply", presentation.Amber
		out.Content, out.AllowedMentions = supportMentions("", setup.StaffRoleID)
	}
	if t.Status != repository.SupportClosed {
		out.Components = supportButtons(t.ID)
	}
	return out
}
