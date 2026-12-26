package discord

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Production, 2026-12-25, commit 22142df: the reply to a message of six killfeed cards was read
// as carrying one of them, because Discord answered with card text that was not letter for
// letter the text that was sent. The other five stayed queued and were sent again, so a burst
// of 94 cards went out as messages of 6, 6, 6 ... each repeating five cards of the one before
// (52 log lines "carries only some of the cards sent", sent=6 carried=1).
//
// The stand-in Discord here answers with altered text for every card. A group is sent once and
// each card is shown once.
func TestP2ReplyWithAlteredTextDoesNotResendTheGroup(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	w.cardsPerMessage = 6
	w.replyText = func(s string) string { return "~" + s }
	release := w.holdSend(1)
	t.Cleanup(release)
	p := w.start(t, FeedModeImmediate, 50)
	p.acceptAll(1, 1)
	b09Recv(t, "the first send to begin", w.held)
	p.acceptAll(2, 13) // queued together while the first card is being sent
	release()
	b09Await(t, "the queue to empty", func() bool { return p.feed.Health().Pending == 0 })
	p.stop()
	if got := w.visible(p.channel); fmt.Sprint(got) != fmt.Sprint(b09IDs(1, 13)) {
		t.Fatalf("visible = %v, want cards 1-13 once each", got)
	}
	if got := w.sendCount(); got != 3 {
		t.Fatalf("%d requests, want 3 (one card, then two messages of six)", got)
	}
}

// What is logged when a reply's text differs names the part and the place, and never the text.
func TestP2TextDifferenceIsDescribedWithoutTheText(t *testing.T) {
	sent := embedTitled("PLAYER ELIMINATED")
	sent.Description = "Killer-Name eliminated Victim-Name"
	got := embedTitled("PLAYER ELIMINATED")
	got.Description = "Killer-Name eliminated  Victim-Name"
	d := describeTextDifference(sent, got)
	for _, want := range []string{"part=description", "sent_len=34", "reply_len=35", "at=23"} {
		if !strings.Contains(d, want) {
			t.Fatalf("%q lacks %q", d, want)
		}
	}
	if strings.Contains(d, "Killer") || strings.Contains(d, "Victim") {
		t.Fatalf("%q quotes the card", d)
	}
	if d := describeTextDifference(sent, sent); d != "" {
		t.Fatalf("no difference described as %q", d)
	}
}

func messageTitled(titles ...string) *discordgo.Message {
	msg := &discordgo.Message{ID: "m"}
	for _, t := range titles {
		msg.Embeds = append(msg.Embeds, embedTitled(t))
	}
	return msg
}

// Phase 2.1: what an answer proves is decided by what the request was and what the message is -
// never by the text of its cards (this replaces the stop-gap's carriedBy table, which took a
// reply by its number of cards against whatever was waiting).
func TestP21JudgeReply(t *testing.T) {
	f := NewRotatingFeed(&ownerAPI{self: "bot"}, nil, "", nil, time.Minute, 10)
	msg := func(channel, author, hook string, embeds int) *discordgo.Message {
		m := &discordgo.Message{ID: "m", ChannelID: channel, WebhookID: hook}
		if author != "" {
			m.Author = &discordgo.User{ID: author}
		}
		for i := 0; i < embeds; i++ {
			m.Embeds = append(m.Embeds, embedTitled("~altered~"))
		}
		return m
	}
	noID := msg("c", "bot", "", 3)
	noID.ID = ""
	for _, c := range []struct {
		name   string
		reply  *discordgo.Message
		n      int
		nonced bool
		first  string
		want   replyProof
		reason string
	}{
		{"the group, text altered", msg("c", "bot", "", 3), 3, true, "", proofGroup, ""},
		{"no message", nil, 3, true, "", proofNone, ReasonReplyMissing},
		{"no id", noID, 3, true, "", proofNone, ReasonReplyNoID},
		{"no channel named: the channel asked for", msg("", "bot", "", 3), 3, true, "", proofGroup, ""},
		{"another channel", msg("other", "bot", "", 3), 3, true, "", proofNone, ReasonReplyWrongChannel},
		{"the channel the attempt was first sent to", msg("first", "bot", "", 3), 3, true, "first", proofGroup, ReasonAttemptElsewhere},
		{"another author", msg("c", "someone", "", 3), 3, true, "", proofNone, ReasonReplyForeignAuthor},
		{"a foreign webhook", msg("c", "", "hook-9", 3), 3, true, "", proofNone, ReasonReplyForeignAuthor},
		{"no embeds", msg("c", "bot", "", 0), 3, true, "", proofNone, ReasonReplyNoEmbeds},
		{"the nonce's message holds one card", msg("c", "bot", "", 1), 3, true, "", proofHeadOnly, ReasonPriorHeadOnly},
		{"the nonce's message holds fewer cards", msg("c", "bot", "", 2), 3, true, "", proofHeadOnly, ReasonPriorUnproven},
		{"the nonce's message holds more cards", msg("c", "bot", "", 4), 3, true, "", proofHeadOnly, ReasonPriorUnproven},
		{"no nonce and another size", msg("c", "bot", "", 2), 3, false, "", proofNone, ReasonReplyCountMismatch},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, reason, _ := f.judgeReply("c", c.first, c.n, c.nonced, time.Time{}, c.reply)
			if got != c.want || reason != c.reason {
				t.Fatalf("proof %d reason %q, want %d %q", got, reason, c.want, c.reason)
			}
		})
	}
}

// ownerAPI is a sender that knows its own user id and nothing else.
type ownerAPI struct{ self string }

func (a *ownerAPI) ChannelMessagesBulkDelete(string, []string, ...discordgo.RequestOption) error {
	return nil
}
func (a *ownerAPI) ChannelMessageSendComplex(string, *discordgo.MessageSend, ...discordgo.RequestOption) (*discordgo.Message, error) {
	return nil, nil
}
func (a *ownerAPI) SelfUserID() string { return a.self }
func (a *ownerAPI) OwnsMessage(_ string, m *discordgo.Message) (bool, bool) {
	return m != nil && m.WebhookID == "" && m.Author != nil && m.Author.ID == a.self, true
}
