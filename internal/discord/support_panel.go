package discord

import (
	"fmt"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/presentation"
)

// The public support channel (docs/SUPPORT_TICKETS.md "The support channel"): one read-only channel
// in the support category with one message, whose button starts the /ticket flow.

const (
	SupportPanelChannelName = "support"
	// TicketOpenButtonID is the panel's button. Unlike the other ticket ids it sits on a public
	// message, so it is answered privately and never edits what it sits on.
	TicketOpenButtonID = TicketPrefix + "open"

	supportPanelTopic = "Open a private ticket with this server's staff."
	// supportPanelVersion changes when the text below does, so posted panels are edited once.
	supportPanelVersion = "1"
)

// SupportPanelAPI is the slice of Discord the panel needs.
type SupportPanelAPI interface {
	SupportGuildAPI
	ChannelMessage(channelID, messageID string) (*discordgo.Message, error)
	ChannelMessages(channelID string, limit int) ([]*discordgo.Message, error)
	ChannelMessageEditComplex(edit *discordgo.MessageEdit) (*discordgo.Message, error)
}

func (a ShopTicketSession) ChannelMessage(channelID, messageID string) (*discordgo.Message, error) {
	return a.S.ChannelMessage(channelID, messageID)
}

func (a ShopTicketSession) ChannelMessages(channelID string, limit int) ([]*discordgo.Message, error) {
	return a.S.ChannelMessages(channelID, limit, "", "", "")
}

func (a ShopTicketSession) ChannelMessageEditComplex(edit *discordgo.MessageEdit) (*discordgo.Message, error) {
	return a.S.ChannelMessageEditComplex(edit)
}

// SupportPanelShown names what the panel says while tickets are open or closed.
func SupportPanelShown(open bool) string {
	if open {
		return "open-" + supportPanelVersion
	}
	return "closed-" + supportPanelVersion
}

func supportPanelParts(open bool) ([]*discordgo.MessageEmbed, []discordgo.MessageComponent) {
	embed := &discordgo.MessageEmbed{Author: presentation.BrandAuthor("Support"), Title: "🎫 Support", Color: presentation.Amber,
		Description: "Need help with your account, points or something in the game? Open a ticket and staff will answer you.\n\n" +
			"• Only you and staff can read your ticket.\n" +
			"• Link your gamertag with `/link` first.\n" +
			"• " + ticketOrderHint}
	if !open {
		embed.Title = "🎫 Support is closed"
		embed.Description = "This server is not taking new tickets right now. Tickets that are already open can still be answered."
	}
	return []*discordgo.MessageEmbed{embed}, []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
		discordgo.Button{Label: "Open support", Style: discordgo.PrimaryButton, CustomID: TicketOpenButtonID, Disabled: !open},
	}}}
}

// BuildSupportPanel is the panel's message.
func BuildSupportPanel(open bool) *discordgo.MessageSend {
	embeds, components := supportPanelParts(open)
	return &discordgo.MessageSend{Embeds: embeds, Components: components, AllowedMentions: &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}}}
}

// BuildSupportPanelEdit changes a posted panel to the same message.
func BuildSupportPanelEdit(channelID, messageID string, open bool) *discordgo.MessageEdit {
	embeds, components := supportPanelParts(open)
	return &discordgo.MessageEdit{Channel: channelID, ID: messageID, Embeds: &embeds, Components: &components}
}

// madeByBot reports whether a channel carries the bot's own access entry, which every support channel
// and category the bot creates has. A name alone never makes a channel ours.
func madeByBot(ch *discordgo.Channel, botID string) bool {
	for _, o := range ch.PermissionOverwrites {
		if o != nil && botID != "" && o.ID == botID && o.Type == discordgo.PermissionOverwriteTypeMember && o.Allow&shopTicketAccess == shopTicketAccess {
			return true
		}
	}
	return false
}

// EnsureSupportPanelChannel returns the panel channel in the category: one the bot created earlier and
// could not record, or a new one.
func EnsureSupportPanelChannel(api SupportPanelAPI, guildID, categoryID string) (string, error) {
	channels, err := api.GuildChannels(guildID)
	if err != nil {
		return "", fmt.Errorf("list channels: %w", err)
	}
	botID := api.BotUserID()
	for _, ch := range channels {
		if ch != nil && ch.ParentID == categoryID && ch.Type == discordgo.ChannelTypeGuildText && ch.Name == SupportPanelChannelName &&
			ch.Topic == supportPanelTopic && madeByBot(ch, botID) {
			return ch.ID, nil
		}
	}
	read := int64(discordgo.PermissionViewChannel | discordgo.PermissionReadMessageHistory)
	ch, err := api.GuildChannelCreateComplex(guildID, discordgo.GuildChannelCreateData{
		Name: SupportPanelChannelName, Type: discordgo.ChannelTypeGuildText, Topic: supportPanelTopic, ParentID: categoryID,
		PermissionOverwrites: []*discordgo.PermissionOverwrite{
			{ID: guildID, Type: discordgo.PermissionOverwriteTypeRole, Allow: read, Deny: supportTyping},
			{ID: botID, Type: discordgo.PermissionOverwriteTypeMember, Allow: shopTicketAccess},
		},
	})
	if err != nil {
		return "", fmt.Errorf("create the support channel: %w", err)
	}
	return ch.ID, nil
}

// FindSupportPanelMessage returns a panel the bot posted in the channel and could not record, or "".
func FindSupportPanelMessage(api SupportPanelAPI, channelID string) (string, error) {
	messages, err := api.ChannelMessages(channelID, 20)
	if err != nil {
		return "", err
	}
	for _, m := range messages {
		if m == nil || m.Author == nil || m.Author.ID != api.BotUserID() {
			continue
		}
		for _, row := range m.Components {
			if r, ok := row.(*discordgo.ActionsRow); ok {
				for _, c := range r.Components {
					if b, ok := c.(*discordgo.Button); ok && b.CustomID == TicketOpenButtonID {
						return m.ID, nil
					}
				}
			}
		}
	}
	return "", nil
}
