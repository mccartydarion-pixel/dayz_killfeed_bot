package discord

import (
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/killfeed"
)

type f10MonitorEditor struct{ sent []string }

func (e *f10MonitorEditor) ChannelMessageSendEmbed(channelID string, _ *discordgo.MessageEmbed) (*discordgo.Message, error) {
	e.sent = append(e.sent, channelID)
	return &discordgo.Message{ID: "m"}, nil
}

func (e *f10MonitorEditor) ChannelMessageEditEmbed(channelID, messageID string, _ *discordgo.MessageEmbed) (*discordgo.Message, error) {
	e.sent = append(e.sent, channelID)
	return &discordgo.Message{ID: messageID}, nil
}

// F10: an ADM monitor bound to no guild (its server's guild row has no Discord guild) has no
// legacy channel. It never reads a setup stored under the empty guild id, as the kill and death
// feeds never do.
func TestF10ADMMonitorWithoutAGuildHasNoLegacyChannel(t *testing.T) {
	store := NewInMemorySetupStore()
	if err := store.Save(GuildSetup{GuildID: "", ADMMonitorChannelID: "stray-monitor"}); err != nil {
		t.Fatal(err)
	}
	editor := &f10MonitorEditor{}
	monitor := NewADMMonitorPublisher(editor, store, "", 7, "", nil)
	monitor.Update(killfeed.AdmSnapshot{CurrentFile: "a.ADM"})
	monitor.HandleDownload(killfeed.DownloadReport{ServerID: 7, File: "a.ADM", Result: "failure", ErrorClass: "timeout"})
	if len(editor.sent) != 0 {
		t.Fatalf("a monitor bound to no guild posted to %v, want nothing", editor.sent)
	}
}
