//go:build integration

package killfeed

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// PH06 cross-binary harness, the step. One run of this test is one bot process for one game
// server: it reads the fake Nitrado listing its step file describes, through the engine, parser,
// persistence queue and repositories this test binary was BUILT with, against the database in
// TEST_DATABASE_URL, and prints what it posted and rewarded.
//
// It is written with nothing newer than commit 9a66f4b offers, so the same file compiles in a
// checkout of that commit: the test binary built there is the earlier executable, run against
// the upgraded schema. TestPH06CrossBinaryPostgres (ph06_xbin_integration_test.go) drives both.
// Without PH06_XBIN_STEP it does nothing.

type ph06XbinFile struct {
	Path     string `json:"path"`
	Content  string `json:"content"`
	Modified int64  `json:"modified"` // unix seconds
}

type ph06XbinStep struct {
	Guild   string           `json:"guild"`   // discord_guild_id of the scenario's guild
	Service string           `json:"service"` // provider_service_id of its one server
	Phases  [][]ph06XbinFile `json:"phases"`  // the listing, phase by phase; the process polls after each
}

type ph06XbinResult struct {
	KillCards   int `json:"kill_cards"`
	DeathCards  int `json:"death_cards"`
	RewardCalls int `json:"reward_calls"`
	KillLines   int `json:"kill_lines_parsed"`
}

const ph06XbinMarker = "PH06XBIN "

func TestPH06CrossBinaryStep(t *testing.T) {
	stepPath := os.Getenv("PH06_XBIN_STEP")
	if stepPath == "" {
		t.Skip("PH06_XBIN_STEP is not set: this is the per-process step of TestPH06CrossBinaryPostgres")
	}
	raw, err := os.ReadFile(stepPath)
	if err != nil {
		t.Fatal(err)
	}
	var step ph06XbinStep
	if err := json.Unmarshal(raw, &step); err != nil {
		t.Fatal(err)
	}
	pool := b10Pool(t)
	ctx := context.Background()
	guildID, err := repository.NewGuildRepository(pool).UpsertGuild(ctx, repository.GuildRecord{DiscordGuildID: step.Guild})
	if err != nil {
		t.Fatal(err)
	}
	server, err := repository.NewServerRepository(pool).UpsertGameServer(ctx, repository.GameServer{GuildID: guildID, Provider: "fixture",
		ProviderServiceID: step.Service, Game: "dayz", Platform: "PLAYSTATION", Status: "CONNECTED", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	f := newBootFake()
	pub, rewards := &fixturePublisher{}, &b10Rewards{}
	e := NewEngine(f, step.Service, NewADMParser())
	e.SetDurableCheckpoint(pgCheckpoints{repository.NewCheckpointRepository(pool)}, guildID, server.ID)
	e.SetKillPublisher(pub)
	e.SetDeathPublisher(pub)
	store := rankedADMStore{repository.NewPlayerRepository(pool), repository.NewKillRepository(pool), repository.NewDeathRepository(pool)}
	q := NewPersistenceQueueWithServerID(store, guildID, server.ID, step.Service)
	q.SetKillPostProcessor(rewards)
	runCtx, cancel := context.WithCancel(ctx)
	go q.Run(runCtx)
	e.SetPersistence(q)
	for _, phase := range step.Phases {
		for _, file := range phase {
			f.put(file.Path, file.Content, time.Unix(file.Modified, 0).UTC())
		}
		for i := 0; i < 5; i++ {
			e.lastBootScan = time.Time{}
			if err := e.PollOnce(ctx); err != nil {
				t.Fatalf("poll: %v", err)
			}
		}
	}
	cancel()
	q.Close()
	var res ph06XbinResult
	res.KillCards, res.DeathCards = pub.counts()
	_, res.RewardCalls = rewards.totals()
	res.KillLines = int(e.metrics.ExplicitKillsParsed)
	out, _ := json.Marshal(res)
	fmt.Println(ph06XbinMarker + string(out))
}
