package discord

import (
	"fmt"
	"strings"
	"testing"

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

// The first card of a reply is the card whose nonce made the message, so its text is the one
// certain comparison: when it differs, the reply's text says nothing about the other cards and
// the message is taken by its number of cards. When it is the same, a card with other text is
// another card (TestP2OverlappingGroupsUnderOneNonceLoseNoCard) and stays queued.
func TestP2CarriedByWhenTheReplyTextDiffers(t *testing.T) {
	item := func(title string) feedItem { return feedItem{embed: embedTitled(title)} }
	waiting := []feedItem{item("a"), item("b"), item("c"), item("d")}
	reply := func(titles ...string) []string { return titles }
	for _, c := range []struct {
		name     string
		reply    []string
		sent     int
		known    bool
		want     string
		wantDiff bool
	}{
		{"same text, the group", reply("a", "b", "c"), 3, false, "[true true true false]", false},
		{"same first, another card behind it", reply("a", "x", "c"), 3, false, "[true false true false]", false},
		{"every text altered", reply("~a", "~b", "~c"), 3, false, "[true true true false]", true},
		{"altered, an earlier and shorter attempt", reply("~a", "~b"), 3, false, "[true true false false]", true},
		{"altered, an earlier and longer attempt", reply("~a", "~b", "~c", "~d"), 3, false, "[true true true true]", true},
		{"first unaltered but this feed's replies are known to differ", reply("a", "~b", "~c"), 3, true, "[true true true false]", false},
		{"no embeds in the reply", nil, 2, false, "[true true false false]", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			msg := messageTitled(c.reply...)
			got, differs := carriedBy(msg, waiting, c.sent, c.known)
			if fmt.Sprint(got) != c.want || differs != c.wantDiff {
				t.Fatalf("carried %v differs %v, want %s differs %v", got, differs, c.want, c.wantDiff)
			}
		})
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
