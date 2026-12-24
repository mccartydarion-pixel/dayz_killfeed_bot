package ranked

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Protected behaviour (audit C02): a player's rank and a faction's rank are two systems.
//
//   - Player rank: this package's tiers (Rookie to Master), reached with ranked points recorded
//     per kill in ranked_awards for a ranked_seasons row.
//   - Faction rank: a faction's position on the faction leaderboard, computed by
//     internal/factionstats from the faction's own statistics. Faction member roles (leader,
//     officer, member) live in internal/factionhub.
//
// Neither side may be built from the other: the player policy imports no faction package, and the
// faction packages neither import this package nor read the ranked tables.
func TestPlayerAndFactionRanksStaySeparate(t *testing.T) {
	const module = "github.com/yourname/dayz-killfeed/internal/"
	factionPackages := []string{"factionstats", "factionhub", "factions", "factionassets"}
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	// production walks the non-test Go files of one internal package.
	production := func(pkg string, visit func(path string, src []byte, imports []string)) {
		t.Helper()
		files := 0
		err := filepath.WalkDir(filepath.Join(root, pkg), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			parsed, err := parser.ParseFile(token.NewFileSet(), path, src, parser.ImportsOnly)
			if err != nil {
				return err
			}
			var imports []string
			for _, imp := range parsed.Imports {
				p, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					return err
				}
				imports = append(imports, p)
			}
			files++
			visit(path, src, imports)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if files == 0 {
			t.Fatalf("internal/%s has no production Go files; the package list in this test is out of date", pkg)
		}
	}

	production("ranked", func(path string, _ []byte, imports []string) {
		for _, imp := range imports {
			for _, faction := range factionPackages {
				if imp == module+faction || strings.HasPrefix(imp, module+faction+"/") {
					t.Errorf("%s imports %s: the player rank policy must not depend on a faction package", path, imp)
				}
			}
		}
	})
	for _, faction := range factionPackages {
		production(faction, func(path string, src []byte, imports []string) {
			for _, imp := range imports {
				if imp == module+"ranked" {
					t.Errorf("%s imports internal/ranked: a faction rank must not be built from player tiers", path)
				}
			}
			for _, table := range []string{"ranked_awards", "ranked_seasons"} {
				if strings.Contains(string(src), table) {
					t.Errorf("%s reads %s: faction ranks must not be computed from the player ranked ledger", path, table)
				}
			}
		})
	}
}

// The seven player tiers are fixed names in a fixed order; a faction leaderboard position is a
// plain number and is never one of them.
func TestPlayerTiersAreTheSevenNamedLevels(t *testing.T) {
	want := []Tier{Rookie, Bronze, Silver, Gold, Platinum, Diamond, Master}
	if len(orderedTiers) != len(want) {
		t.Fatalf("%d tiers, want %d", len(orderedTiers), len(want))
	}
	for i, tier := range want {
		if orderedTiers[i] != tier || tier.Level() != i+1 {
			t.Fatalf("tier %d = %q level %d, want %q level %d", i, orderedTiers[i], orderedTiers[i].Level(), tier, i+1)
		}
	}
}
