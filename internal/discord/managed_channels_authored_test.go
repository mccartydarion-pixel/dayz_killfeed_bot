package discord

import (
	"errors"
	"testing"

	"github.com/bwmarrin/discordgo"
)

// A feed of a server with its own identity is posted through a webhook the bot created, so the
// author is the webhook. The layout check counted only the bot's own account and reported a
// working feed channel as "no Champion content could be posted in this channel".
func TestChampionWroteAnyCountsTheBotsOwnWebhook(t *testing.T) {
	const bot = "100"
	member := &discordgo.Message{Author: &discordgo.User{ID: "42"}}
	asBot := &discordgo.Message{Author: &discordgo.User{ID: bot}}
	viaOurs := &discordgo.Message{Author: &discordgo.User{ID: "555", Bot: true}, WebhookID: "555"}
	viaTheirs := &discordgo.Message{Author: &discordgo.User{ID: "777", Bot: true}, WebhookID: "777"}
	ours := &discordgo.Webhook{ID: "555", Name: feedWebhookName, User: &discordgo.User{ID: bot}}
	oursByApp := &discordgo.Webhook{ID: "555", ApplicationID: bot}
	theirs := &discordgo.Webhook{ID: "777", Name: feedWebhookName, User: &discordgo.User{ID: "42"}}

	cases := []struct {
		name      string
		msgs      []*discordgo.Message
		hooks     []*discordgo.Webhook
		want      bool
		wantLists int
	}{
		{"the bot's own account", []*discordgo.Message{member, asBot}, nil, true, 0},
		{"the bot's own account beside webhook messages", []*discordgo.Message{viaTheirs, asBot}, []*discordgo.Webhook{theirs}, true, 0},
		{"only the bot's webhook (created by the bot's user)", []*discordgo.Message{member, viaOurs, nil}, []*discordgo.Webhook{theirs, ours}, true, 1},
		{"only the bot's webhook (owned by the bot's application)", []*discordgo.Message{viaOurs}, []*discordgo.Webhook{oursByApp}, true, 1},
		{"a webhook of the same name somebody else made", []*discordgo.Message{viaTheirs}, []*discordgo.Webhook{theirs, ours}, false, 1},
		{"a webhook message whose webhook is gone", []*discordgo.Message{viaOurs}, nil, false, 1},
		{"members only: the webhooks are not listed", []*discordgo.Message{member}, []*discordgo.Webhook{ours}, false, 0},
		{"an empty channel", nil, []*discordgo.Webhook{ours}, false, 0},
	}
	for _, c := range cases {
		lists := 0
		got, err := championWroteAny(c.msgs, bot, func() ([]*discordgo.Webhook, error) {
			lists++
			return c.hooks, nil
		})
		if err != nil || got != c.want || lists != c.wantLists {
			t.Errorf("%s: got %v (err %v) after %d webhook lists, want %v after %d", c.name, got, err, lists, c.want, c.wantLists)
		}
	}

	// A message whose author id equals the bot's but that came from a webhook is judged by the
	// webhook, not by the author field.
	spoof := &discordgo.Message{Author: &discordgo.User{ID: bot}, WebhookID: "777"}
	if got, _ := championWroteAny([]*discordgo.Message{spoof}, bot, func() ([]*discordgo.Webhook, error) { return []*discordgo.Webhook{theirs}, nil }); got {
		t.Error("a foreign webhook message carrying the bot's id as author was counted")
	}

	// The webhooks could not be read: not counted, and the caller is told why.
	if got, err := championWroteAny([]*discordgo.Message{viaOurs}, bot, func() ([]*discordgo.Webhook, error) { return nil, errors.New("HTTP 403") }); got || err == nil {
		t.Errorf("unreadable webhooks: got %v err %v, want false and an error", got, err)
	}
}
