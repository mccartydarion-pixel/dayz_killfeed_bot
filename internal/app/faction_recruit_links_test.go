package app

import (
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/factionhub"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Protected behaviour (audit C02): Discord cards and replies already posted carry the plural
// /dashboard/player/factions/... address. The website moved those pages to the singular
// /dashboard/player/faction/... and redirects the plural form (lib/nav/redirects.ts, "Player
// Hub"). Old messages cannot be rewritten, so the shapes emitted here must stay inside the set the
// website redirects.

// websiteRedirectsPluralFactionPath mirrors the website's plural faction redirect sources.
var websiteRedirectsPluralFactionPath = regexp.MustCompile(`^/dashboard/player/factions(/(mine|applications|leaderboards|create|[0-9]+(/manage)?))?$`)

func TestFactionRecruitCardLinksUseTheRedirectedPluralPath(t *testing.T) {
	const site = "https://site.example"
	f := repository.HubFaction{ID: 42, Name: "Wasteland Kings", Tag: "WK", RecruitmentStatus: factionhub.RecruitmentOpen}
	embed, comps := BuildFactionRecruitCard(f, nil, "", site)
	if embed.URL != site+"/dashboard/player/factions/42" {
		t.Fatalf("card title link = %q", embed.URL)
	}
	if path := strings.TrimPrefix(embed.URL, site); !websiteRedirectsPluralFactionPath.MatchString(path) {
		t.Fatalf("card title link %q is not a path the website redirects", path)
	}
	// The "View on Champion" button is the same address as the title.
	links := 0
	for _, b := range recruitButtons(t, comps) {
		if b.Style != discordgo.LinkButton {
			continue
		}
		links++
		if b.URL != embed.URL {
			t.Fatalf("link button = %q, want the card link %q", b.URL, embed.URL)
		}
	}
	if links != 1 {
		t.Fatalf("%d link buttons on the card, want 1", links)
	}
	// The "already in a faction" reply sends the player to their own faction page.
	reply := recruitFailureText(factionhub.ErrAlreadyInFaction, &f, site)
	if !strings.HasSuffix(reply, " "+site+"/dashboard/player/factions/mine") {
		t.Fatalf("already-in-a-faction reply = %q", reply)
	}
}

// Every faction page address written in faction_recruit.go (card, join reply, apply reply,
// failure reply) is one of three known plural shapes, and each is a path the website redirects.
// A new or changed shape must be added to the website's redirects first, then here.
func TestFactionRecruitSourceEmitsOnlyRedirectedFactionPaths(t *testing.T) {
	src, err := os.ReadFile("faction_recruit.go")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, m := range regexp.MustCompile(`/dashboard/player/faction[A-Za-z0-9/%_-]*`).FindAllString(string(src), -1) {
		found[m] = true
	}
	got := make([]string, 0, len(found))
	for m := range found {
		got = append(got, m)
	}
	sort.Strings(got)
	want := []string{"/dashboard/player/factions/%d", "/dashboard/player/factions/applications", "/dashboard/player/factions/mine"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("faction page addresses in faction_recruit.go = %v, want %v", got, want)
	}
	for _, shape := range got {
		path := strings.ReplaceAll(shape, "%d", "42")
		if !websiteRedirectsPluralFactionPath.MatchString(path) {
			t.Fatalf("%q is not a path the website redirects", shape)
		}
	}
}
