package discord

// Production hardening PH02: a stored ADM monitor message is never called ours on the strength
// of its id.

import (
	"errors"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
)

// fakeReader answers ChannelMessage for the ownership checks and counts deletes.
type fakeReader struct {
	msg     *discordgo.Message
	err     error
	reads   int
	deleted []string
}

func (f *fakeReader) ChannelMessage(string, string) (*discordgo.Message, error) {
	f.reads++
	return f.msg, f.err
}
func (f *fakeReader) ChannelMessageSendEmbed(string, *discordgo.MessageEmbed) (*discordgo.Message, error) {
	return nil, errors.New("not used")
}
func (f *fakeReader) ChannelMessageEditEmbed(string, string, *discordgo.MessageEmbed) (*discordgo.Message, error) {
	return nil, errors.New("not used")
}
func (f *fakeReader) ChannelMessageDelete(_ string, id string) error {
	f.deleted = append(f.deleted, id)
	return nil
}

// A stored id is not proof. Only a message that exists in the expected channel, written by the
// bot, and carrying the ADM monitor panel is OWNED; a timeout or a permission failure proves
// neither deletion nor ownership, and nothing but an OWNED message is ever deleted.
func TestPH02ADMMonitorOwnershipIsVerifiedNotAssumed(t *testing.T) {
	const bot, channel, id = "bot-1", "chan-admin", "msg-9"
	panel := BuildADMMonitorEmbed(killfeed.AdmSnapshot{CurrentFile: "fixture.ADM"}, time.Now())
	own := func() *discordgo.Message {
		return &discordgo.Message{ID: id, ChannelID: channel, Author: &discordgo.User{ID: bot}, Embeds: []*discordgo.MessageEmbed{panel}}
	}
	cases := []struct {
		name       string
		msg        *discordgo.Message
		err        error
		want       MonitorOwnership
		wantDelete bool
		wantGone   bool
	}{
		{"the bot's own panel", own(), nil, MonitorOwned, true, true},
		{"already deleted", nil, restErr(404, 10008, ""), MonitorGone, false, true},
		{"channel deleted", nil, restErr(404, discordCodeUnknownChannel, ""), MonitorGone, false, true},
		{"written by someone else", func() *discordgo.Message { m := own(); m.Author = &discordgo.User{ID: "another-bot"}; return m }(), nil, MonitorNotOurs, false, false},
		{"the bot's message, but another panel", func() *discordgo.Message {
			m := own()
			m.Embeds = []*discordgo.MessageEmbed{{Title: "Leaderboard"}}
			return m
		}(), nil, MonitorNotOurs, false, false},
		{"the bot's message with no embed", func() *discordgo.Message { m := own(); m.Embeds = nil; return m }(), nil, MonitorNotOurs, false, false},
		{"in another channel", func() *discordgo.Message { m := own(); m.ChannelID = "chan-other"; return m }(), nil, MonitorNotOurs, false, false},
		{"no permission to read", nil, restErr(403, discordCodeMissingAccess, ""), MonitorUnknown, false, false},
		{"timeout", nil, errors.New("i/o timeout"), MonitorUnknown, false, false},
		{"rate limited", nil, restErr(429, 0, "5"), MonitorUnknown, false, false},
		{"author not given", func() *discordgo.Message { m := own(); m.Author = nil; return m }(), nil, MonitorUnknown, false, false},
	}
	for _, c := range cases {
		r := &fakeReader{msg: c.msg, err: c.err}
		if got, _ := VerifyADMMonitorMessage(r, bot, channel, id); got != c.want {
			t.Errorf("%s: verdict = %s, want %s", c.name, got, c.want)
		}
		r = &fakeReader{msg: c.msg, err: c.err}
		gone, verdict, _ := RetireVerifiedADMMonitorMessage(r, bot, channel, id)
		if verdict != c.want || gone != c.wantGone || (len(r.deleted) == 1) != c.wantDelete || r.reads != 1 {
			t.Errorf("%s: retire gone=%v verdict=%s deleted=%v reads=%d", c.name, gone, verdict, r.deleted, r.reads)
		}
	}
	// Without the bot's own id authorship cannot be proven: UNKNOWN, and no delete.
	r := &fakeReader{msg: own()}
	if gone, verdict, _ := RetireVerifiedADMMonitorMessage(r, "", channel, id); gone || verdict != MonitorUnknown || len(r.deleted) != 0 {
		t.Fatalf("no bot id: gone=%v verdict=%s deleted=%v", gone, verdict, r.deleted)
	}
	// An editor that cannot read: UNKNOWN, and no delete.
	if verdict, _ := VerifyADMMonitorMessage(struct{}{}, bot, channel, id); verdict != MonitorUnknown {
		t.Fatalf("an editor that cannot read gave %s", verdict)
	}
}
