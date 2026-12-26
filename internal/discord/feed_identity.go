package discord

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Feed identity (docs/FEED_IDENTITY.md): an installation may have its feed messages posted under
// its own name and avatar. Discord only allows that through a channel webhook, so a feed whose
// server has an identity enabled is sent through a Champion-owned webhook in the feed's channel.
// Everything that is not a plain feed message - slash commands, panels, DMs - is still the bot.
//
// The feed never depends on it: no identity, a message a webhook cannot carry, a missing Manage
// Webhooks permission or any webhook error all fall back to the ordinary bot send.

// feedWebhookName is the webhook Champion creates and reuses in a feed channel.
const feedWebhookName = "Champion Feed"

const (
	feedIdentityTTL        = time.Minute      // how long a server's identity is cached
	feedWebhookRetryAfter  = 10 * time.Minute // how long a channel that refused a webhook is left alone
	feedIdentityLookupTime = 3 * time.Second
)

// FeedIdentityStore resolves a server's enabled feed identity.
type FeedIdentityStore interface {
	FeedIdentityForServer(ctx context.Context, serverID int64) (repository.FeedIdentitySettings, bool, error)
}

// FeedIdentityAPI is the Discord surface the identity sender needs. *discordgo.Session and
// *FeedSession both satisfy it; a FeedSession additionally brings the nonce-enforced send.
type FeedIdentityAPI interface {
	ChannelMessagesBulkDelete(channelID string, messages []string, options ...discordgo.RequestOption) error
	ChannelMessageDelete(channelID, messageID string, options ...discordgo.RequestOption) error
	ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, options ...discordgo.RequestOption) (*discordgo.Message, error)
	ChannelWebhooks(channelID string, options ...discordgo.RequestOption) ([]*discordgo.Webhook, error)
	WebhookCreate(channelID, name, avatar string, options ...discordgo.RequestOption) (*discordgo.Webhook, error)
	WebhookExecute(webhookID, token string, wait bool, data *discordgo.WebhookParams, options ...discordgo.RequestOption) (*discordgo.Message, error)
	WebhookMessageDelete(webhookID, token, messageID string, options ...discordgo.RequestOption) error
}

type cachedIdentity struct {
	identity repository.FeedIdentitySettings
	ok       bool
	at       time.Time
}

type cachedWebhook struct {
	id, token string
	failedAt  time.Time // non-zero: the channel refused a webhook; retry after feedWebhookRetryAfter
}

// FeedIdentity is the process-wide identity resolver and webhook cache shared by every feed.
type FeedIdentity struct {
	store FeedIdentityStore
	now   func() time.Time

	mu         sync.Mutex
	identities map[int64]cachedIdentity
	webhooks   map[string]cachedWebhook
	// sent remembers which webhook posted each recent message, so a feed that cleans up its own
	// previous batch can delete those through the webhook (which needs no extra permission)
	// instead of as the bot (which would need Manage Messages for a message it did not author).
	sent      map[string]cachedWebhook
	sentOrder []string
	// owned is, per channel, the webhooks this process verified as created by the bot (found
	// with the bot as creator, or created here). Only their messages are the feed's own.
	owned map[string]map[string]bool
	// listed is, per channel, every webhook the channel had when its webhooks were last listed
	// for a look (VerifyFeedHooks), and listedAt when that was.
	listed   map[string]map[string]bool
	listedAt map[string]time.Time

	viaWebhook atomic.Int64
	fallbacks  atomic.Int64
	unknown    atomic.Int64 // webhook requests that were not answered
}

func NewFeedIdentity(store FeedIdentityStore) *FeedIdentity {
	return &FeedIdentity{store: store, now: time.Now, identities: map[int64]cachedIdentity{}, webhooks: map[string]cachedWebhook{}, sent: map[string]cachedWebhook{}, owned: map[string]map[string]bool{},
		listed: map[string]map[string]bool{}, listedAt: map[string]time.Time{}}
}

// Invalidate forgets a server's cached identity so a settings change applies to the next message.
func (f *FeedIdentity) Invalidate(serverID int64) {
	if f == nil {
		return
	}
	f.mu.Lock()
	delete(f.identities, serverID)
	f.mu.Unlock()
}

// Stats reports messages sent under an identity and identity sends that fell back to the bot.
func (f *FeedIdentity) Stats() (viaWebhook, fallbacks int64) {
	if f == nil {
		return 0, 0
	}
	return f.viaWebhook.Load(), f.fallbacks.Load()
}

func (f *FeedIdentity) identity(serverID int64) (repository.FeedIdentitySettings, bool) {
	now := f.now()
	f.mu.Lock()
	if c, hit := f.identities[serverID]; hit && now.Sub(c.at) < feedIdentityTTL {
		f.mu.Unlock()
		return c.identity, c.ok
	}
	f.mu.Unlock()
	if f.store == nil {
		return repository.FeedIdentitySettings{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), feedIdentityLookupTime)
	defer cancel()
	identity, ok, err := f.store.FeedIdentityForServer(ctx, serverID)
	if err != nil {
		// Unknown is not cached: the next message asks again, and this one goes out as the bot.
		slog.Warn("component=feed_identity", "event", "lookup_failed", "server_id", serverID, "err", err.Error())
		return repository.FeedIdentitySettings{}, false
	}
	f.mu.Lock()
	f.identities[serverID] = cachedIdentity{identity: identity, ok: ok, at: now}
	f.mu.Unlock()
	return identity, ok
}

// ownedWebhook reports whether hook is one the bot created: its creator is the bot's user, or
// the application that made it is the bot's. The name alone proves nothing - anyone with Manage
// Webhooks can create a webhook called "Champion Feed".
func ownedWebhook(h *discordgo.Webhook, self string) bool {
	if h == nil || self == "" {
		return false
	}
	return (h.User != nil && h.User.ID == self) || h.ApplicationID == self
}

func (f *FeedIdentity) noteOwned(channelID, hookID string) {
	f.mu.Lock()
	if f.owned[channelID] == nil {
		f.owned[channelID] = map[string]bool{}
	}
	f.owned[channelID][hookID] = true
	f.mu.Unlock()
}

func (f *FeedIdentity) ownsHook(channelID, hookID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.owned[channelID][hookID]
}

// webhook returns the Champion webhook of a channel, finding or creating it on first use. An
// existing webhook is reused only when the bot created it and it belongs to this channel; a
// webhook of the same name made by someone else is left alone and a new one is created. While
// the bot's own user id is not known no webhook can be verified, and the feed sends as the bot.
// options are the request options of the send this is part of (a stopping feed's context).
func (f *FeedIdentity) webhook(api FeedIdentityAPI, channelID string, options ...discordgo.RequestOption) (cachedWebhook, bool) {
	now := f.now()
	f.mu.Lock()
	c, hit := f.webhooks[channelID]
	f.mu.Unlock()
	if hit {
		if c.token != "" {
			return c, true
		}
		if now.Sub(c.failedAt) < feedWebhookRetryAfter {
			return cachedWebhook{}, false
		}
	}
	self := ""
	if si, ok := api.(selfIdentifier); ok {
		self = si.SelfUserID()
	}
	if self == "" {
		// Not cached as a failure: the id is known as soon as the gateway is ready.
		slog.Warn("component=feed_identity", "event", "webhook_unavailable", "channel_id", channelID, "err", "the bot's own user id is not known yet; a webhook cannot be verified")
		return cachedWebhook{}, false
	}
	found := cachedWebhook{}
	foreign := 0
	hooks, err := api.ChannelWebhooks(channelID, options...)
	if err == nil {
		for _, h := range hooks {
			if h == nil || h.Name != feedWebhookName || h.Token == "" {
				continue
			}
			if !ownedWebhook(h, self) || (h.ChannelID != "" && h.ChannelID != channelID) {
				foreign++
				continue
			}
			found = cachedWebhook{id: h.ID, token: h.Token}
			break
		}
		if foreign > 0 {
			slog.Warn("component=feed_identity", "event", "foreign_webhook_ignored", "channel_id", channelID, "count", foreign,
				"note", "a webhook with the feed's name that the bot did not create is never used")
		}
		if found.token == "" {
			if cancelled := optionsCancelled(options); cancelled != nil {
				err = cancelled
			} else {
				var created *discordgo.Webhook
				if created, err = api.WebhookCreate(channelID, feedWebhookName, "", options...); err == nil && created != nil && created.Token != "" {
					found = cachedWebhook{id: created.ID, token: created.Token}
				}
			}
		}
	}
	if found.token == "" {
		reason := "no usable webhook"
		if err != nil {
			reason = truncateErr(err)
		}
		slog.Warn("component=feed_identity", "event", "webhook_unavailable", "channel_id", channelID, "err", reason)
		found = cachedWebhook{failedAt: now}
	} else {
		f.noteOwned(channelID, found.id)
	}
	f.mu.Lock()
	f.webhooks[channelID] = found
	f.mu.Unlock()
	return found, found.token != ""
}

// feedHookListTTL is how long a channel's webhook list is trusted by the looks that follow it.
const feedHookListTTL = time.Minute

// FeedUsesHook reports whether the server's feed messages go out through a webhook now: an
// identity is enabled. (A lookup that fails reads as no identity, as it does for a send.)
func (s *identitySender) FeedUsesHook() bool {
	_, ok := s.identities.identity(s.serverID)
	return ok
}

// FeedSenderRef names who will send the next feed message in channelID, for the attempt's record:
// "hook:<webhook id>" under an identity ("hook:" while the webhook is not known yet), otherwise
// the bot. A send under an identity that falls back to the bot is still recorded as the
// webhook's: the record says what may have posted the card, and a webhook has no nonce.
func (s *identitySender) FeedSenderRef(channelID string, _ ...discordgo.RequestOption) string {
	if s.FeedUsesHook() {
		s.identities.mu.Lock()
		c := s.identities.webhooks[channelID]
		s.identities.mu.Unlock()
		return senderHookPrefix + c.id
	}
	if id := s.SelfUserID(); id != "" {
		return "bot:" + id
	}
	return ""
}

// VerifyFeedHooks lists channelID's webhooks and notes which of them the bot created, so that a
// look after a restart can tell this installation's webhook messages from another's. Read only:
// no webhook is created. false when the list could not be read (or the bot's id is not known).
func (s *identitySender) VerifyFeedHooks(channelID string, options ...discordgo.RequestOption) bool {
	f := s.identities
	now := f.now()
	f.mu.Lock()
	at, ok := f.listedAt[channelID]
	f.mu.Unlock()
	if ok && now.Sub(at) < feedHookListTTL {
		return true
	}
	self := s.SelfUserID()
	if self == "" {
		return false
	}
	hooks, err := s.FeedIdentityAPI.ChannelWebhooks(channelID, options...)
	if err != nil {
		slog.Warn("component=feed_identity", "event", "webhook_list_failed", "channel_id", channelID, "err", truncateErr(err))
		return false
	}
	listed := make(map[string]bool, len(hooks))
	for _, h := range hooks {
		if h == nil {
			continue
		}
		listed[h.ID] = true
		if ownedWebhook(h, self) && (h.ChannelID == "" || h.ChannelID == channelID) {
			f.noteOwned(channelID, h.ID)
		}
	}
	f.mu.Lock()
	if len(f.listed) >= feedSentRemembered {
		f.listed, f.listedAt = map[string]map[string]bool{}, map[string]time.Time{}
	}
	f.listed[channelID], f.listedAt[channelID] = listed, now
	f.mu.Unlock()
	return true
}

// FeedHookListed reports whether hookID was among channelID's webhooks when they were last
// listed, or is one this process verified as the bot's.
func (s *identitySender) FeedHookListed(channelID, hookID string) bool {
	f := s.identities
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listed[channelID][hookID] || f.owned[channelID][hookID]
}

// feedSentRemembered bounds the sent-message memory; feeds only ever delete their latest batch.
const feedSentRemembered = 2048

func (f *FeedIdentity) remember(messageID string, hook cachedWebhook) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sentOrder) >= feedSentRemembered {
		delete(f.sent, f.sentOrder[0])
		f.sentOrder = f.sentOrder[1:]
	}
	f.sent[messageID] = hook
	f.sentOrder = append(f.sentOrder, messageID)
}

// sentBy returns (and forgets) the webhook that posted messageID.
func (f *FeedIdentity) sentBy(messageID string) (cachedWebhook, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	hook, ok := f.sent[messageID]
	if ok {
		delete(f.sent, messageID)
	}
	return hook, ok
}

func (f *FeedIdentity) forgetWebhook(channelID string) {
	f.mu.Lock()
	delete(f.webhooks, channelID)
	f.mu.Unlock()
}

// Sender wraps a feed's Discord API for one server. The result satisfies every feed sender
// interface (HitSender, rotatingFeedAPI). A nil FeedIdentity returns api unchanged.
func (f *FeedIdentity) Sender(api FeedIdentityAPI, serverID int64) FeedIdentityAPI {
	if f == nil || api == nil {
		return api
	}
	return &identitySender{FeedIdentityAPI: api, identities: f, serverID: serverID}
}

type identitySender struct {
	FeedIdentityAPI
	identities *FeedIdentity
	serverID   int64
}

// webhookCarries reports whether a message can be sent through a webhook as-is. Feed messages are
// embeds and text; anything with attachments, components or a reply stays with the bot.
func webhookCarries(data *discordgo.MessageSend) bool {
	return data != nil && len(data.Files) == 0 && len(data.Components) == 0 && data.Reference == nil && data.File == nil &&
		(len(data.Embeds) > 0 || data.Content != "")
}

func (s *identitySender) ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, options ...discordgo.RequestOption) (*discordgo.Message, error) {
	msg, outcome, err := s.viaWebhook(channelID, data, options...)
	switch outcome {
	case hookSent:
		return msg, nil
	case hookUnknown:
		return nil, err
	}
	if err := optionsCancelled(options); err != nil {
		return nil, err
	}
	return s.FeedIdentityAPI.ChannelMessageSendComplex(channelID, data, options...)
}

// ChannelMessageSendNonce is the idempotent send the immediate feed mode uses. Under an identity
// the card goes through the webhook, which has no nonce. The bot's nonce-enforced send follows
// only when the webhook was not used or Discord refused the request outright; a webhook request
// that was not answered ends the attempt (see viaWebhook), because the bot's nonce would not
// recognise a message the webhook already made.
func (s *identitySender) ChannelMessageSendNonce(channelID string, data *discordgo.MessageSend, nonce string) (*discordgo.Message, error) {
	return s.ChannelMessageSendNonceOptions(channelID, data, nonce)
}

// ChannelMessageSendNonceOptions is ChannelMessageSendNonce with request options (a stopping
// feed's context, feed_stop.go), passed to whichever request carries the card.
func (s *identitySender) ChannelMessageSendNonceOptions(channelID string, data *discordgo.MessageSend, nonce string, options ...discordgo.RequestOption) (*discordgo.Message, error) {
	msg, outcome, err := s.viaWebhook(channelID, data, options...)
	switch outcome {
	case hookSent:
		return msg, nil
	case hookUnknown:
		return nil, err
	}
	// The stop deadline may have passed while the webhook was tried: no new request then.
	if err := optionsCancelled(options); err != nil {
		return nil, err
	}
	if nos, ok := s.FeedIdentityAPI.(nonceOptionSender); ok {
		return nos.ChannelMessageSendNonceOptions(channelID, data, nonce, options...)
	}
	if ns, ok := s.FeedIdentityAPI.(nonceSender); ok {
		return ns.ChannelMessageSendNonce(channelID, data, nonce)
	}
	return s.FeedIdentityAPI.ChannelMessageSendComplex(channelID, data, options...)
}

// ChannelMessages reads a channel's recent messages when the wrapped sender can (feed_reconcile.go).
func (s *identitySender) ChannelMessages(channelID string, limit int, beforeID, afterID, aroundID string, options ...discordgo.RequestOption) ([]*discordgo.Message, error) {
	if reader, ok := s.FeedIdentityAPI.(historyReader); ok {
		return reader.ChannelMessages(channelID, limit, beforeID, afterID, aroundID, options...)
	}
	return nil, errors.New("discord: this sender cannot read a channel's messages")
}

// A webhook send ends one of four ways, and they are kept apart.
type hookOutcome int

const (
	hookNotUsed hookOutcome = iota // no identity, a message a webhook cannot carry, or no webhook: nothing was sent
	hookSent                       // Discord answered with the message
	hookRefused                    // Discord answered with an error: nothing was created
	hookUnknown                    // no answer, a server error or an empty reply: the message may exist
)

// viaWebhook posts data under the server's identity. hookNotUsed and hookRefused leave the
// message unsent, and the caller sends it as the bot so the feed never loses it. hookUnknown
// returns a webhookUnknownError and the caller sends nothing more: the card stays with the feed
// as an unanswered send and is looked for in the channel before any second attempt.
func (s *identitySender) viaWebhook(channelID string, data *discordgo.MessageSend, options ...discordgo.RequestOption) (*discordgo.Message, hookOutcome, error) {
	identity, ok := s.identities.identity(s.serverID)
	if !ok || !webhookCarries(data) {
		return nil, hookNotUsed, nil
	}
	hook, ok := s.identities.webhook(s.FeedIdentityAPI, channelID, options...)
	if !ok {
		s.identities.fallbacks.Add(1)
		return nil, hookNotUsed, nil
	}
	if err := optionsCancelled(options); err != nil {
		return nil, hookUnknown, err // nothing was sent, and nothing may be: the caller stops
	}
	mentions := data.AllowedMentions
	if mentions == nil {
		mentions = &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}}
	}
	msg, err := s.FeedIdentityAPI.WebhookExecute(hook.id, hook.token, true, &discordgo.WebhookParams{
		Content: data.Content, Username: identity.Name, AvatarURL: identity.AvatarURL, Embeds: data.Embeds, AllowedMentions: mentions,
	}, options...)
	if err == nil && msg != nil {
		s.identities.viaWebhook.Add(1)
		s.identities.remember(msg.ID, hook)
		return msg, hookSent, nil
	}
	if err == nil {
		err = errWebhookEmptyReply
	}
	if kind := DeliveryFaultKind(err); err == errWebhookEmptyReply || kind == FaultNoResponse || kind == FaultServerError {
		// Discord may have accepted it. The webhook is kept (it is not known to be gone) and
		// no bot send follows.
		s.identities.unknown.Add(1)
		slog.Warn("component=feed_identity", "event", "webhook_send_unanswered", "channel_id", channelID, "err", truncateErr(err),
			"action", "no second send; the card is looked for in the channel first")
		return nil, hookUnknown, &webhookUnknownError{err: err}
	}
	// Discord refused: the webhook may have been deleted or the identity rejected. Look it up
	// afresh next time and let this message go out as the bot.
	slog.Warn("component=feed_identity", "event", "webhook_send_failed", "channel_id", channelID, "err", truncateErr(err))
	s.identities.forgetWebhook(channelID)
	s.identities.fallbacks.Add(1)
	return nil, hookRefused, err
}

// ChannelMessageDelete deletes one feed card. A card this process posted through a webhook is
// deleted through it. A card the bot cannot delete as itself - one a webhook posted before a
// restart, which the bot may only remove with Manage Messages - is retried through the channel's
// Champion webhook.
func (s *identitySender) ChannelMessageDelete(channelID, messageID string, options ...discordgo.RequestOption) error {
	if hook, viaWebhook := s.identities.sentBy(messageID); viaWebhook {
		return s.FeedIdentityAPI.WebhookMessageDelete(hook.id, hook.token, messageID, options...)
	}
	err := s.FeedIdentityAPI.ChannelMessageDelete(channelID, messageID, options...)
	if err == nil || isUnknownMessage(err) {
		return err
	}
	if _, enabled := s.identities.identity(s.serverID); !enabled {
		return err
	}
	if cancelled := optionsCancelled(options); cancelled != nil {
		return err
	}
	hook, ok := s.identities.webhook(s.FeedIdentityAPI, channelID, options...)
	if !ok {
		return err
	}
	if hookErr := s.FeedIdentityAPI.WebhookMessageDelete(hook.id, hook.token, messageID, options...); hookErr == nil {
		return nil
	}
	return err
}

// ChannelMessagesBulkDelete deletes a feed's previous batch. Messages this sender posted through
// a webhook are deleted through that webhook; the rest go to the bot as before.
func (s *identitySender) ChannelMessagesBulkDelete(channelID string, messages []string, options ...discordgo.RequestOption) error {
	var own []string
	var firstErr error
	for _, id := range messages {
		hook, viaWebhook := s.identities.sentBy(id)
		if !viaWebhook {
			own = append(own, id)
			continue
		}
		if cancelled := optionsCancelled(options); cancelled != nil {
			if firstErr == nil {
				firstErr = cancelled
			}
			own = append(own, id) // not deleted: left to the caller's own accounting
			continue
		}
		if err := s.FeedIdentityAPI.WebhookMessageDelete(hook.id, hook.token, id, options...); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if len(own) > 0 {
		if err := s.FeedIdentityAPI.ChannelMessagesBulkDelete(channelID, own, options...); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
