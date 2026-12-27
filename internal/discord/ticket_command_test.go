package discord

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
)

func TestTicketServerMenuFitsDiscord(t *testing.T) {
	var servers []TicketServer
	for i := 1; i <= 30; i++ {
		servers = append(servers, TicketServer{InstallationID: int64(i), Name: strings.Repeat("é", 150)})
	}
	servers[0].Name = " "
	view := BuildTicketServerMenu(servers)
	menu := view.Components[0].(discordgo.ActionsRow).Components[0].(discordgo.SelectMenu)
	if len(menu.Options) != 25 || !strings.Contains(view.Content, "website") {
		t.Fatalf("%d options, content %q", len(menu.Options), view.Content)
	}
	if menu.Options[0].Label != "Server #1" || len([]rune(menu.Options[1].Label)) > 100 {
		t.Fatalf("labels %q, %q", menu.Options[0].Label, menu.Options[1].Label)
	}
}

func TestTicketTopicsAndForm(t *testing.T) {
	view := BuildTicketTopics(TicketServer{InstallationID: 7, Name: "**@everyone**"})
	if view.AllowedMentions == nil || len(view.AllowedMentions.Parse) != 0 || strings.Contains(view.Content, "for **@everyone**") {
		t.Fatalf("the server name is not plain text: %+v", view)
	}
	seen := 0
	for _, row := range view.Components {
		for _, c := range row.(discordgo.ActionsRow).Components {
			b := c.(discordgo.Button)
			id, topic, ok := ParseTicketID(b.CustomID, TicketTopicPrefix)
			if !ok || id != 7 || b.Label == "" {
				t.Fatalf("button %+v", b)
			}
			form := BuildTicketForm(id, topic, 4, 100, 1000)
			if fid, ftopic, ok := ParseTicketID(form.CustomID, TicketFormPrefix); !ok || fid != 7 || ftopic != topic || len([]rune(form.Title)) > 45 {
				t.Fatalf("form %+v", form)
			}
			if _, err := json.Marshal(form); err != nil {
				t.Fatal(err)
			}
			seen++
		}
	}
	if seen != len(supportCategoryLabels) {
		t.Fatalf("%d topics, want %d", seen, len(supportCategoryLabels))
	}
	for _, bad := range []string{"", "7", "7:ORDER", "0:BUG", "-1:BUG", "x:BUG", "7:BUG:1"} {
		if _, _, ok := ParseTicketID(fmt.Sprint(TicketTopicPrefix, bad), TicketTopicPrefix); ok {
			t.Fatalf("%q was accepted", bad)
		}
	}
}
