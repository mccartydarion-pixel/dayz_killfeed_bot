package factionstats

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/factionhub"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

func TestInstallationActivityLimitIsClampedAndScopedByTheInstallationsGuild(t *testing.T) {
	store := newFakeStore()
	store.setBoard(1, 2, 70, 90, nil)
	svc := NewService(store, Options{})
	for asked, want := range map[int]int{0: 12, -5: 12, 1: 1, 12: 12, 20: 20, 21: 20, 100000: 20} {
		page, err := svc.GetInstallationRecentActivity(context.Background(), 1, 2, asked)
		if err != nil {
			t.Fatal(err)
		}
		last := store.installationActivityCalls[len(store.installationActivityCalls)-1]
		if last != [4]int64{1, 2, 70, int64(want)} || page.Limit != want {
			t.Fatalf("limit %d: store asked %v, page limit %d, want organization 1, installation 2, guild 70, limit %d", asked, last, page.Limit, want)
		}
		if page.Items == nil {
			t.Fatal("no events is an explicit empty list")
		}
	}
}

func TestInstallationActivityOfAForeignInstallationIsNotFoundAndReadsNothing(t *testing.T) {
	store := newFakeStore()
	store.setBoard(1, 2, 70, 90, nil)
	svc := NewService(store, Options{})
	for _, c := range [][2]int64{{9, 2}, {1, 3}} {
		if _, err := svc.GetInstallationRecentActivity(context.Background(), c[0], c[1], 12); !errors.Is(err, factionhub.ErrNotFound) {
			t.Fatalf("organization %d installation %d: %v, want not found", c[0], c[1], err)
		}
	}
	if len(store.installationActivityCalls) != 0 {
		t.Fatalf("a foreign installation must not reach the events query: %v", store.installationActivityCalls)
	}
}

func TestInstallationActivityFailureIsAnErrorNotAnEmptyFeed(t *testing.T) {
	store := newFakeStore()
	store.setBoard(1, 2, 70, 90, nil)
	boom := errors.New("boom")
	store.installationActivity = func(int) ([]repository.HubInstallationActivityRow, error) { return nil, boom }
	if page, err := NewService(store, Options{}).GetInstallationRecentActivity(context.Background(), 1, 2, 12); !errors.Is(err, boom) || page != nil {
		t.Fatalf("got %+v, %v", page, err)
	}
}

// An item is the faction's own event, field for field, plus the faction's id and name.
func TestInstallationActivityItemIsTheFactionsOwnEventPlusItsFaction(t *testing.T) {
	at := time.Date(2026, 12, 24, 10, 11, 12, 987654000, time.UTC)
	victim, weapon, dist, tag := "Enemy One", "Mosin", 312.34, "AlphaTag"
	row := repository.HubActivityRow{At: at, Src: repository.ActivitySrcKill, ID: 77, Type: ActivityLongshot,
		SubjectDiscordID: "d1", SubjectUsername: "alpha", SubjectGlobalName: "Alpha", SubjectAvatar: "av", SubjectGamertag: &tag,
		VictimName: &victim, Weapon: &weapon, Distance: &dist, Longshot: true}
	store := newFakeStore()
	store.setBoard(1, 2, 70, 90, nil)
	store.installationActivity = func(int) ([]repository.HubInstallationActivityRow, error) {
		return []repository.HubInstallationActivityRow{{HubActivityRow: row, FactionID: 5, FactionName: "Public Record"}}, nil
	}
	page, err := NewService(store, Options{}).GetInstallationRecentActivity(context.Background(), 1, 2, 12)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(page)
	own, _ := json.Marshal(toEvent(row))
	want := `{"items":[{"factionId":5,"factionName":"Public Record","event":` + string(own) + `}],"limit":12}`
	if string(got) != want {
		t.Fatalf("contract changed:\n got %s\nwant %s", got, want)
	}
	const pinned = `{"id":"k77","type":"LONGSHOT","occurredAt":"2026-12-24T10:11:12Z","member":{"discordUserId":"d1","displayName":"Alpha","avatar":"av","gamertag":"AlphaTag"},"details":{"distanceMeters":312.3,"headshot":false,"longshot":true,"victim":"Enemy One","weapon":"Mosin"}}`
	if string(own) != pinned {
		t.Fatalf("event shape:\n got %s\nwant %s", own, pinned)
	}
}
