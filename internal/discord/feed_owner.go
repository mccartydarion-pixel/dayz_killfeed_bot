package discord

import (
	"context"
	"errors"
	"net/http"

	"github.com/bwmarrin/discordgo"
)

// Ownership of what a feed finds in a channel (production hardening phase 2, 2A). A message read
// from a channel settles a card, and becomes a message the feed may later delete, only when it
// was written by this installation's own sender: the bot itself (author id = the bot's user id,
// no webhook) or a webhook this process verified as created by the bot. A bot flag, a name, an
// avatar or identical text is not ownership: another bot can post the same card.

// messageOwner is the sender's answer to "did you write this message?". known is false when the
// sender cannot tell (it does not know its own user id yet): nothing is proven then.
type messageOwner interface {
	OwnsMessage(channelID string, msg *discordgo.Message) (owned, known bool)
}

// selfIdentifier gives the bot's own user id, "" while it is not known.
type selfIdentifier interface {
	SelfUserID() string
}

// SelfUserID is the user id of the bot this session is logged in as ("" before the gateway's
// READY has been seen).
func (f *FeedSession) SelfUserID() string {
	if f == nil || f.S == nil || f.S.State == nil {
		return ""
	}
	f.S.State.RLock()
	defer f.S.State.RUnlock()
	if f.S.State.User == nil {
		return ""
	}
	return f.S.State.User.ID
}

// OwnsMessage: a message the bot wrote as itself.
func (f *FeedSession) OwnsMessage(_ string, msg *discordgo.Message) (owned, known bool) {
	self := f.SelfUserID()
	if self == "" {
		return false, false
	}
	return msg != nil && msg.WebhookID == "" && msg.Author != nil && msg.Author.ID == self, true
}

// SelfUserID passes the wrapped sender's.
func (s *identitySender) SelfUserID() string {
	if si, ok := s.FeedIdentityAPI.(selfIdentifier); ok {
		return si.SelfUserID()
	}
	return ""
}

// OwnsMessage: the bot's own message, or one posted through a webhook this process verified as
// the bot's in that channel. A webhook message from any other webhook is not ours, whatever its
// name or avatar.
func (s *identitySender) OwnsMessage(channelID string, msg *discordgo.Message) (owned, known bool) {
	if msg != nil && msg.WebhookID != "" {
		return s.identities.ownsHook(channelID, msg.WebhookID), true
	}
	if owner, ok := s.FeedIdentityAPI.(messageOwner); ok {
		return owner.OwnsMessage(channelID, msg)
	}
	return false, false
}

// webhookUnknownError is a webhook request whose outcome is not known: no answer, a cut
// connection, a server error or an empty reply. The message may exist under the webhook, where
// no nonce protects a second request - so it is never followed by another send until the card
// was looked for (feed_reconcile.go).
type webhookUnknownError struct{ err error }

func (e *webhookUnknownError) Error() string {
	return "discord: webhook send not answered: " + e.err.Error()
}
func (e *webhookUnknownError) Unwrap() error { return e.err }

var errWebhookEmptyReply = errors.New("the webhook answered without a message")

func isWebhookUnknown(err error) bool {
	var u *webhookUnknownError
	return errors.As(err, &u)
}

// optionsCancelled reports the error of the context a request's options carry, nil when there is
// none or it is still live. A stopping feed's context ends at its deadline (feed_stop.go): no new
// request - a fallback included - may start after that.
func optionsCancelled(options []discordgo.RequestOption) error {
	if len(options) == 0 {
		return nil
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://discord.invalid/", nil)
	if err != nil {
		return nil
	}
	cfg := &discordgo.RequestConfig{Request: req}
	for _, opt := range options {
		if opt != nil {
			opt(cfg)
		}
	}
	if cfg.Request == nil {
		return nil
	}
	return cfg.Request.Context().Err()
}
