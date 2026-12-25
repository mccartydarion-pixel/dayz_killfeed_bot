package app

// Production hardening PH02: the worker's one cleanup of a stranded ADM monitor panel (F11) reads
// the message first when it can, and deletes only what is provably the bot's own panel.

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/config"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

type ph02Editor struct {
	msg     *discordgo.Message
	readErr error
	reads   int
	deletes [][2]string
}

func (e *ph02Editor) ChannelMessageSendEmbed(string, *discordgo.MessageEmbed) (*discordgo.Message, error) {
	return nil, errors.New("not used")
}
func (e *ph02Editor) ChannelMessageEditEmbed(string, string, *discordgo.MessageEmbed) (*discordgo.Message, error) {
	return nil, errors.New("not used")
}
func (e *ph02Editor) ChannelMessage(string, string) (*discordgo.Message, error) {
	e.reads++
	return e.msg, e.readErr
}
func (e *ph02Editor) ChannelMessageDelete(channelID, messageID string) error {
	e.deletes = append(e.deletes, [2]string{channelID, messageID})
	return nil
}

func TestPH02StrandedMonitorPanelIsDeletedOnlyWhenProvablyOurs(t *testing.T) {
	const bound, legacyChannel, stored, bot = "guild-bound", "chan-legacy-adm", "msg-old", "bot-1"
	store := discord.NewInMemorySetupStore()
	if err := store.Save(discord.GuildSetup{GuildID: bound, ADMMonitorChannelID: legacyChannel}); err != nil {
		t.Fatal(err)
	}
	panel := discord.BuildADMMonitorEmbed(killfeed.AdmSnapshot{CurrentFile: "fixture.ADM"}, time.Now())
	ours := func() *discordgo.Message {
		return &discordgo.Message{ID: stored, ChannelID: legacyChannel, Author: &discordgo.User{ID: bot}, Embeds: []*discordgo.MessageEmbed{panel}}
	}
	row := repository.GameServer{ID: 77, GuildID: 5}
	cases := []struct {
		name        string
		msg         *discordgo.Message
		readErr     error
		wantDeleted bool
		wantID      string
		wantCleared bool
	}{
		{"the bot's own panel is deleted and the id cleared", ours(), nil, true, "", true},
		{"another author's message is left alone and the id kept", func() *discordgo.Message { m := ours(); m.Author.ID = "someone-else"; return m }(), nil, false, stored, false},
		{"the bot's other message is left alone", func() *discordgo.Message {
			m := ours()
			m.Embeds = []*discordgo.MessageEmbed{{Title: "Top killers"}}
			return m
		}(), nil, false, stored, false},
		{"a timeout proves nothing: kept", nil, errors.New("i/o timeout"), false, stored, false},
		{"no permission proves nothing: kept", nil, f11RESTLike(403, 50001), false, stored, false},
		{"already gone: id cleared, no delete", nil, f11RESTLike(404, 10008), false, "", true},
	}
	for _, c := range cases {
		a := &App{Config: &config.Config{DiscordGuildID: bound}, botUserIDFn: func() string { return bot }}
		editor := &ph02Editor{msg: c.msg, readErr: c.readErr}
		cleared := false
		got := a.retireStrandedADMMonitorMessage(context.Background(), row, store, editor, stored, func(id string) { cleared = id == "" })
		if got != c.wantID || (len(editor.deletes) == 1) != c.wantDeleted || cleared != c.wantCleared || editor.reads != 1 {
			t.Errorf("%s: id %q deletes %v cleared %v reads %d", c.name, got, editor.deletes, cleared, editor.reads)
		}
		if c.wantDeleted && (editor.deletes[0] != [2]string{legacyChannel, stored}) {
			t.Errorf("%s: deleted %v, want exactly the stored message in the legacy channel", c.name, editor.deletes)
		}
	}
	// Without a known bot id (the session is not ready) the F11 path is unchanged: one delete
	// attempt of the stored message, as its own tests pin.
	a := &App{Config: &config.Config{DiscordGuildID: bound}}
	editor := &ph02Editor{msg: ours()}
	if got := a.retireStrandedADMMonitorMessage(context.Background(), row, store, editor, stored, func(string) {}); got != "" || len(editor.deletes) != 1 || editor.reads != 0 {
		t.Fatalf("unverifiable path: id %q deletes %v reads %d", got, editor.deletes, editor.reads)
	}
}

func f11RESTLike(status, code int) error {
	return &discordgo.RESTError{Response: &http.Response{StatusCode: status, Header: http.Header{}}, Message: &discordgo.APIErrorMessage{Code: code}}
}
