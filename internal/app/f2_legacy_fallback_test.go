package app

import (
	"context"
	"testing"

	"github.com/yourname/dayz-killfeed/internal/config"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// F2: when the server's own guild cannot be looked up, no kill delivery is built at all. The
// bound guild's legacy channel and the environment channel are never the answer.
func TestF2KillDeliveryIsNotBuiltWhenTheServersGuildIsUnknown(t *testing.T) {
	store := discord.NewInMemorySetupStore()
	if err := store.Save(discord.GuildSetup{GuildID: "bound-guild", KillfeedChannelID: "bound-legacy"}); err != nil {
		t.Fatal(err)
	}
	a := &App{Config: &config.Config{DiscordGuildID: "bound-guild", KillfeedChannelID: "env-chan"}} // no guild repository
	publisher, feed, err := a.killfeedDelivery(context.Background(), repository.GameServer{ID: 7, GuildID: 3}, store, nil)
	if err == nil || publisher != nil || feed != nil {
		t.Fatalf("kill delivery = %v, %v, err %v; want none and an error", publisher, feed, err)
	}
}

// F10: the same holds for the death feed and the ADM monitor, which share the rule
// (App.legacyChannelGuild): no delivery is built when the server's own guild cannot be looked up.
func TestF10DeathAndMonitorDeliveryAreNotBuiltWhenTheServersGuildIsUnknown(t *testing.T) {
	store := discord.NewInMemorySetupStore()
	if err := store.Save(discord.GuildSetup{GuildID: "bound-guild", DeathChannelID: "bound-death", ADMMonitorChannelID: "bound-monitor"}); err != nil {
		t.Fatal(err)
	}
	a := &App{Config: &config.Config{DiscordGuildID: "bound-guild"}} // no guild repository
	row := repository.GameServer{ID: 7, GuildID: 3}
	publisher, feed, err := a.deathfeedDelivery(context.Background(), row, store, nil)
	if err == nil || publisher != nil || feed != nil {
		t.Errorf("death delivery = %v, %v, err %v; want none and an error", publisher, feed, err)
	}
	monitor, err := a.admMonitorDelivery(context.Background(), row, store, nil, "", nil)
	if err == nil || monitor != nil {
		t.Errorf("ADM monitor = %v, err %v; want none and an error", monitor, err)
	}
}
