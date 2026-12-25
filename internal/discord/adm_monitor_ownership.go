package discord

import (
	"errors"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
)

// ADM monitor ownership (production hardening PH02). A stored message id alone is not proof that
// a message is this server's ADM monitor panel: ids outlive route changes, and the row may have
// been written by an older release. Before a panel is treated as stale - and before anything is
// done to it - the message itself is read and four things are checked: it is in the channel it
// is believed to be in, the bot wrote it, it is an ADM monitor panel, and the caller still owns
// the id (it is the id currently stored for the server). Anything that cannot be proven is
// UNKNOWN, and UNKNOWN never licenses a delete.

// MonitorOwnership is the verdict on one stored ADM monitor message.
type MonitorOwnership string

const (
	// MonitorOwned: the message exists in that channel, the bot wrote it, and it is an ADM
	// monitor panel.
	MonitorOwned MonitorOwnership = "OWNED"
	// MonitorGone: Discord says the message (or its channel) does not exist.
	MonitorGone MonitorOwnership = "GONE"
	// MonitorNotOurs: the message exists but the bot did not write it, or it is not an ADM
	// monitor panel. It must never be edited or deleted on the strength of the stored id.
	MonitorNotOurs MonitorOwnership = "NOT_OURS"
	// MonitorUnknown: the message could not be read (no permission, a timeout, a rate limit, a
	// server error, or no way to read at all). Not proof of deletion and not proof of ownership.
	MonitorUnknown MonitorOwnership = "UNKNOWN"
)

// isADMMonitorPanel reports whether an embed is the ADM monitor panel: it carries the heading
// BuildADMMonitorEmbed gives every panel (title, and author line when the brand uses one) and
// the panel's "**Status**" description.
func isADMMonitorPanel(e *discordgo.MessageEmbed) bool {
	ref := BuildADMMonitorEmbed(killfeed.AdmSnapshot{}, time.Time{})
	if e.Title != ref.Title || !strings.HasPrefix(e.Description, "**Status**") {
		return false
	}
	if ref.Author != nil && (e.Author == nil || e.Author.Name != ref.Author.Name) {
		return false
	}
	return true
}

// messageFetcher reads one message. *SessionAPI implements it.
type messageFetcher interface {
	ChannelMessage(channelID, messageID string) (*discordgo.Message, error)
}

// CanReadMessages reports whether editor can read a message back (and so verify one).
func CanReadMessages(editor any) bool {
	f, ok := editor.(messageFetcher)
	return ok && f != nil
}

// VerifyADMMonitorMessage reads one stored monitor message and says whether it is provably the
// bot's own ADM monitor panel in channelID. One read; nothing is edited or deleted. botUserID is
// the bot's own user id; when it is empty authorship cannot be proven and the verdict for an
// existing message is UNKNOWN.
func VerifyADMMonitorMessage(reader any, botUserID, channelID, messageID string) (MonitorOwnership, error) {
	if channelID == "" || messageID == "" {
		return MonitorUnknown, errors.New("discord: no channel or message to verify")
	}
	fetcher, ok := reader.(messageFetcher)
	if !ok || fetcher == nil {
		return MonitorUnknown, errors.New("discord: this editor cannot read a message")
	}
	msg, err := fetcher.ChannelMessage(channelID, messageID)
	if err != nil {
		if isUnknownMessage(err) {
			return MonitorGone, nil
		}
		return MonitorUnknown, err
	}
	if msg == nil {
		return MonitorUnknown, errors.New("discord: empty message")
	}
	if msg.ChannelID != "" && msg.ChannelID != channelID {
		return MonitorNotOurs, nil
	}
	if botUserID == "" || msg.Author == nil {
		return MonitorUnknown, errors.New("discord: the message's author cannot be checked")
	}
	if msg.Author.ID != botUserID {
		return MonitorNotOurs, nil
	}
	for _, e := range msg.Embeds {
		if e != nil && isADMMonitorPanel(e) {
			return MonitorOwned, nil
		}
	}
	return MonitorNotOurs, nil
}

// RetireVerifiedADMMonitorMessage is RetireADMMonitorMessage for a caller that can prove what it
// deletes: the message is read first and deleted only when it is provably the bot's own ADM
// monitor panel in channelID. gone is true when the message is no longer there (deleted now, or
// already unknown to Discord). A message that is not provably ours is left alone: gone false and
// the verdict returned, so the caller keeps the id and the case stays visible for review.
//
// An editor that cannot read messages gives MonitorUnknown and nothing is deleted.
func RetireVerifiedADMMonitorMessage(editor MessageEditor, botUserID, channelID, messageID string) (gone bool, verdict MonitorOwnership, err error) {
	verdict, err = VerifyADMMonitorMessage(editor, botUserID, channelID, messageID)
	switch verdict {
	case MonitorGone:
		return true, verdict, nil
	case MonitorOwned:
		gone, err = RetireADMMonitorMessage(editor, channelID, messageID)
		return gone, verdict, err
	}
	return false, verdict, err
}
