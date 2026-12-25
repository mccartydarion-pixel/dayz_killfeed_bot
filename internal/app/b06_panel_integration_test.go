//go:build integration

package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Audit B06: the shared provider read of the server panel is not a way around any
// caller's own checks. With a status read for an installation in progress (and later
// stored) that carries a player count:
//   - a caller from another Discord server is refused at once and gets no status;
//   - a member with no staff level still cannot restart or stop the server: a player
//     count on the panel is never permission to control power;
//   - a caller of the installation's own Discord server is served from that one read;
//   - a control action by someone allowed drops the stored status, so the next view
//     reads the provider again.
func TestServerPanelSharedReadIsNotAWayAroundTheCallersGuild(t *testing.T) {
	w := newClientAdminWorld(t)
	calls := withFakeNitradoActions(t, w.a)
	connectNitrado(t, w.a, w.f.OrgID, w.f.OwnerDiscordID)
	w.a.ServerPanels = repository.NewServerPanelRepository(w.a.DB.Pool)
	ctx := context.Background()
	b := newServerPanelBackend(w.a)
	inst := w.f.InstallationID
	owner := discord.PanelCaller{DiscordGuildID: w.f.DiscordGuildID, DiscordUserID: w.f.OwnerDiscordID}
	nobody := discord.PanelCaller{DiscordGuildID: w.f.DiscordGuildID, DiscordUserID: "b06-nobody", RoleIDs: []string{"unmapped"}}
	statusReads := func() int {
		n := 0
		for _, c := range *calls {
			if c == "GET /services/"+w.providerServiceID+"/gameservers" {
				n++
			}
		}
		return n
	}
	powerCalls := func() int {
		n := 0
		for _, c := range *calls {
			if strings.HasPrefix(c, "POST ") {
				n++
			}
		}
		return n
	}

	players := 31
	entered, release := make(chan struct{}), make(chan struct{})
	first := make(chan discord.PanelStatus, 1)
	go func() {
		st, _ := b.sharedStatus(ctx, inst, false, func(_ context.Context, now time.Time) (discord.PanelStatus, error) {
			close(entered)
			<-release
			return discord.PanelStatus{State: "started", Players: &players, Capacity: 40, ReadAt: now}, nil
		})
		first <- st
	}()
	<-entered
	*calls = nil

	type answer struct {
		st  discord.PanelStatus
		err error
	}
	foreign := make(chan answer, 1)
	go func() {
		st, err := b.PanelStatus(ctx, "another-discord-server", inst, true)
		foreign <- answer{st, err}
	}()
	select {
	case got := <-foreign:
		if !errors.Is(got.err, discord.ErrPanelServerNotFound) || got.st.State != "" || got.st.Players != nil {
			t.Fatalf("a caller from another Discord server, with a read in progress: %+v %v", got.st, got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a caller from another Discord server waited on the shared read")
	}
	if err := b.PanelAct(ctx, nobody, inst, discord.PanelRestart, "b06"); !errors.Is(err, discord.ErrPanelForbidden) {
		t.Fatalf("a member with no staff level restarting while a status read is in progress: %v", err)
	}

	close(release)
	if st := <-first; st.Players == nil || *st.Players != 31 {
		t.Fatalf("the first caller's answer: %+v", st)
	}
	own, err := b.PanelStatus(ctx, w.f.DiscordGuildID, inst, false)
	if err != nil || own.Players == nil || *own.Players != 31 || own.State != "started" {
		t.Fatalf("a caller of the installation's own Discord server: %+v %v", own, err)
	}
	if n := statusReads(); n != 0 {
		t.Fatalf("%d provider reads, want 0: the caller is served from the one shared read", n)
	}
	// The stored status shows 31 players. That changes nothing about who may act.
	if got, err := b.PanelStatus(ctx, "another-discord-server", inst, false); !errors.Is(err, discord.ErrPanelServerNotFound) || got.Players != nil {
		t.Fatalf("a caller from another Discord server, with a stored status: %+v %v", got, err)
	}
	for _, action := range []discord.PanelAction{discord.PanelRestart, discord.PanelStart, discord.PanelStop} {
		if err := b.PanelAct(ctx, nobody, inst, action, "b06"); !errors.Is(err, discord.ErrPanelForbidden) {
			t.Fatalf("a member with no staff level, %s: %v", action, err)
		}
	}
	if n := powerCalls(); n != 0 {
		t.Fatalf("%d power requests reached Nitrado from refused callers: %v", n, *calls)
	}

	// An allowed action is sent, and the status stored before it is dropped.
	if err := b.PanelAct(ctx, owner, inst, discord.PanelStop, "b06"); err != nil {
		t.Fatal(err)
	}
	if n := powerCalls(); n != 1 {
		t.Fatalf("power requests after the owner's stop = %d, want 1: %v", n, *calls)
	}
	after, err := b.PanelStatus(ctx, w.f.DiscordGuildID, inst, false)
	if err != nil {
		t.Fatal(err)
	}
	if n := statusReads(); n != 1 {
		t.Fatalf("provider reads after a control action = %d, want 1 (the stored status must not be reused): %v", n, *calls)
	}
	if after.Players != nil {
		t.Fatalf("the status after the action still carries the earlier player count: %+v", after)
	}
}
