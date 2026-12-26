//go:build integration

package app

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
)

// The bot side of TestP21MatrixWebsiteAgainstLoopbackBot that only this tree has: routed panels
// that record a fault, and the route-repair previews. The baseline bot checkout gets a copy of
// the test with a flavor file that has none of this.

const p21MatrixBot = "candidate"

var p21MatrixPanels struct {
	poster *p21Poster
	start  func()
}

// p21MatrixStartPanels is one process start of the routed panels over the fake Discord.
func p21MatrixStartPanels(t *testing.T, w *p21MatrixWorld) {
	t.Helper()
	guildRowID := mustGuildRowID(t, w.a, w.a1.DiscordGuildID)
	poster := &p21Poster{board: newBoard(), fail: map[string]error{}, calls: map[string]int{}}
	allGuilds := func(ctx context.Context) ([]discord.GuildServers, error) {
		rows, err := w.a.Servers.ListActive(ctx)
		if err != nil {
			return nil, err
		}
		var own []discord.GuildServers
		for _, g := range groupServersByGuild(rows) {
			if g.GuildRowID == guildRowID {
				own = append(own, g)
			}
		}
		if len(own) != 1 {
			return nil, fmt.Errorf("the fixture guild must have its active server, got %d", len(own))
		}
		return own, nil
	}
	p21MatrixPanels.poster = poster
	p21MatrixPanels.start = func() {
		w.a.routePanels = discord.NewRoutePanels(poster, discord.NewRoutePanelStore(w.a.GuildRoutePanels))
		w.a.BountyBoard = discord.NewBountyBoard(w.a.ChannelRoutes, allGuilds, w.a.routePanels, w.a.Bounties)
	}
	p21MatrixPanels.start()
	w.a.BountyBoard.SyncOnce(context.Background())
	if poster.inChannel(w.chBounty) != 1 {
		t.Fatalf("the bounty panel is up before the fault, live=%v", poster.all())
	}
}

// p21MatrixBreakBountyChannel: the owner deletes the bounty channel and the bot restarts.
func p21MatrixBreakBountyChannel(t *testing.T, w *p21MatrixWorld) {
	t.Helper()
	guild := w.a1.DiscordGuildID
	p21MatrixPanels.poster.setFail(w.chBounty, p21DiscordRefusal(http.StatusNotFound, 10003))
	kept := w.verifier.channels[guild][:0]
	for _, ch := range w.verifier.channels[guild] {
		if ch.ID != w.chBounty {
			kept = append(kept, ch)
		}
	}
	w.verifier.channels[guild] = kept
	delete(w.verifier.channelFound, guild+"|"+w.chBounty)
	p21MatrixPanels.start()
	w.a.BountyBoard.SyncOnce(context.Background())
}

// p21MatrixMoveRouteAndBack changes the BOUNTY route somewhere else and back, as a second person
// saving channel routes would: the channel is the same afterwards, the route's revision is not.
func p21MatrixMoveRouteAndBack(t *testing.T, w *p21MatrixWorld) {
	t.Helper()
	guild := w.a1.DiscordGuildID
	for _, ch := range []string{w.chOther, w.chBounty} {
		w.verifier.channels[guild] = append(w.verifier.channels[guild], fakeGuildChannel{ID: w.chBounty, Name: "bounties", Type: discordgo.ChannelTypeGuildText})
		rr := saveChannelRoutes(t, w.a, w.a1.OrgID, w.a1.InstallationID, w.a1.OwnerDiscordID, map[string]string{"BOUNTY": ch})
		w.verifier.channels[guild] = w.verifier.channels[guild][:len(w.verifier.channels[guild])-1]
		if rr.Code != http.StatusOK {
			t.Fatalf("change the route elsewhere: %d %s", rr.Code, rr.Body.String())
		}
	}
}

// p21MatrixRestartBot forgets what a process keeps only in memory about route repair: the
// previews waiting for their confirmation.
func p21MatrixRestartBot(t *testing.T, w *p21MatrixWorld) {
	t.Helper()
	w.a.routeRepairMu.Lock()
	w.a.routeRepairPending = nil
	w.a.routeRepairMu.Unlock()
}

// p21MatrixSyncPanels is the panel worker's own next passes.
func p21MatrixSyncPanels(t *testing.T, w *p21MatrixWorld) {
	t.Helper()
	for i := 0; i < 3; i++ {
		w.a.BountyBoard.SyncOnce(context.Background())
	}
	if p21MatrixPanels.poster.inChannel(w.chNew) != 1 {
		t.Fatalf("exactly one bounty panel in the repaired channel, live=%v", p21MatrixPanels.poster.all())
	}
}
