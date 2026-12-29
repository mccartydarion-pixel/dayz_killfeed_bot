package app

import (
	"testing"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/infopanels"
	"github.com/yourname/dayz-killfeed/internal/linking"
)

// Every action an information panel offers must be one the running bot answers.
func TestInfoPanelButtonsAreAnswered(t *testing.T) {
	routes := &discord.InteractionRouter{}
	discord.NewPublicPanelHandler((*linking.LinkVerificationService)(nil), nil, nil).Register(routes)
	(&App{}).routeTicketCommand(routes)
	answered := map[string]bool{}
	for _, r := range routes.Routes() {
		if r.Kind == "component" {
			answered[r.Match] = true
		}
	}
	for _, id := range infopanels.ActionIDs() {
		if !answered[id] {
			t.Errorf("nothing answers %s", id)
		}
	}
	if len(infopanels.Kinds) != 12 {
		t.Errorf("%d kinds: update docs/INFO_PANELS.md", len(infopanels.Kinds))
	}
}
