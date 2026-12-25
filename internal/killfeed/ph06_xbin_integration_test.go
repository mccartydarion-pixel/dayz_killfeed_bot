//go:build integration

package killfeed

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// PH06 cross-binary harness, the driver: an actual earlier executable against the upgraded
// schema, taking turns with this one on the same guild, server and ADM file.
//
// It needs two compiled test binaries of this package, both built with -tags integration:
//
//	PH06_NEW_TEST_BINARY  this checkout:            go test -tags integration -c -o new.test ./internal/killfeed
//	PH06_OLD_TEST_BINARY  a checkout of 9a66f4b with ph06_xbin_step_integration_test.go copied
//	                      into internal/killfeed:   go test -tags integration -c -o old.test ./internal/killfeed
//
// Each step runs one of them as one bot process (TestPH06CrossBinaryStep). Nothing but the
// database carries over from one step to the next. Without both variables the test is skipped:
// the frozen-statement tests (TestPH06Occurrence*, package prevph06) cover the same rule inside
// one binary; this one shows the frozen statements and the real earlier binary agree.
func TestPH06CrossBinaryPostgres(t *testing.T) {
	oldBin, newBin := os.Getenv("PH06_OLD_TEST_BINARY"), os.Getenv("PH06_NEW_TEST_BINARY")
	if oldBin == "" || newBin == "" {
		t.Skip("PH06_OLD_TEST_BINARY and PH06_NEW_TEST_BINARY are not set")
	}
	pool := b10Pool(t)
	ctx := context.Background()
	head, day1, day2 := ph06TwoDayBoot()
	day3 := ph06Filler("23:59:55", "Late2") + ph06Filler("00:00:05", "Early2") + b10Kill("12:00:00", "V", "K") + b10Death("12:00:30", "Starved")
	boot := b10Noftp + "/" + ph06Boot
	earlier := ph06XbinFile{Path: b10Noftp + "/" + ph06EarlierBoot, Content: quietADM("2026-12-19", "10:00:00"), Modified: b10T0.Add(-24 * time.Hour).Unix()}
	clock := b10T0
	bootFile := func(content string) ph06XbinFile {
		clock = clock.Add(time.Hour) // every listing of the boot is newer than the last
		return ph06XbinFile{Path: boot, Content: content, Modified: clock.Unix()}
	}
	// follow is a process that is running when the boot appears and reads it from byte zero.
	follow := func(content string) [][]ph06XbinFile {
		return [][]ph06XbinFile{{earlier}, {earlier, bootFile(head)}, {earlier, bootFile(content)}}
	}
	// resume is a process that starts on the stored checkpoint and finds the boot grown.
	resume := func(content string) [][]ph06XbinFile {
		return [][]ph06XbinFile{{earlier, bootFile(content)}}
	}

	type scenario struct {
		guild, service string
		cards          ph06XbinResult
	}
	newScenario := func(label string) *scenario {
		suffix := time.Now().UnixNano()
		s := &scenario{guild: fmt.Sprintf("ph06x-%s-%d", label, suffix), service: fmt.Sprintf("ph06x-svc-%s-%d", label, suffix)}
		t.Cleanup(func() {
			if _, err := pool.Exec(context.Background(), `DELETE FROM guilds WHERE discord_guild_id=$1`, s.guild); err != nil {
				t.Logf("cleanup: %v", err)
			}
		})
		return s
	}
	run := func(s *scenario, who, bin, mode string, phases [][]ph06XbinFile) ph06XbinResult {
		t.Helper()
		stepFile := filepath.Join(t.TempDir(), "step.json")
		raw, _ := json.Marshal(ph06XbinStep{Guild: s.guild, Service: s.service, Phases: phases})
		if err := os.WriteFile(stepFile, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bin, "-test.run", "^TestPH06CrossBinaryStep$", "-test.v", "-test.count=1")
		cmd.Env = append(os.Environ(), "PH06_XBIN_STEP="+stepFile, occurrenceModeEnv+"="+mode, occurrenceServersEnv+"=")
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			t.Fatalf("%s: %v\n%s", who, err, out.String())
		}
		sc := bufio.NewScanner(&out)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			if line := sc.Text(); strings.HasPrefix(line, ph06XbinMarker) {
				var res ph06XbinResult
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, ph06XbinMarker)), &res); err != nil {
					t.Fatal(err)
				}
				s.cards.KillCards += res.KillCards
				s.cards.DeathCards += res.DeathCards
				s.cards.RewardCalls += res.RewardCalls
				return res
			}
		}
		t.Fatalf("%s printed no result:\n%s", who, out.String())
		return ph06XbinResult{}
	}
	old := func(s *scenario, what string, phases [][]ph06XbinFile) ph06XbinResult {
		return run(s, "the earlier binary: "+what, oldBin, "on", phases) // the switch means nothing to it
	}
	current := func(s *scenario, what string, phases [][]ph06XbinFile) ph06XbinResult {
		return run(s, "this binary: "+what, newBin, "on", phases)
	}
	rewind := func(s *scenario) {
		t.Helper()
		tag, err := pool.Exec(ctx, `UPDATE adm_checkpoints SET byte_offset=0, pending_partial_line='' WHERE guild_id=(SELECT id FROM guilds WHERE discord_guild_id=$1)`, s.guild)
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("rewind: %d rows, %v", tag.RowsAffected(), err)
		}
	}
	// want: kills (each with exactly one PvP victim death), other deaths, and exactly one card
	// and one reward step per stored kill across every process of the scenario so far.
	want := func(s *scenario, what string, kills int) {
		t.Helper()
		var k, pvp, other, orphan int
		if err := pool.QueryRow(ctx, `WITH g AS (SELECT id FROM guilds WHERE discord_guild_id=$1) SELECT
 (SELECT COUNT(*) FROM kills WHERE guild_id=(SELECT id FROM g)),
 (SELECT COUNT(*) FROM deaths WHERE guild_id=(SELECT id FROM g) AND death_type='PVP'),
 (SELECT COUNT(*) FROM deaths WHERE guild_id=(SELECT id FROM g) AND death_type<>'PVP'),
 (SELECT COUNT(*) FROM kills k WHERE k.guild_id=(SELECT id FROM g) AND NOT EXISTS (SELECT 1 FROM deaths d WHERE d.guild_id=k.guild_id
    AND d.player_id=k.victim_player_id AND d.event_fingerprint='pvp:'||k.event_fingerprint AND d.death_type='PVP'))`, s.guild).Scan(&k, &pvp, &other, &orphan); err != nil {
			t.Fatal(err)
		}
		got := fmt.Sprintf("kills=%d pvp_deaths=%d other_deaths=%d kills_without_victim_death=%d kill_cards=%d death_cards=%d reward_calls=%d",
			k, pvp, other, orphan, s.cards.KillCards, s.cards.DeathCards, s.cards.RewardCalls)
		wanted := fmt.Sprintf("kills=%d pvp_deaths=%d other_deaths=%d kills_without_victim_death=0 kill_cards=%d death_cards=%d reward_calls=%d",
			kills, kills, kills, kills, kills, kills)
		t.Logf("%-78s %s", what+":", got)
		if got != wanted {
			t.Fatalf("%s:\n got  %s\n want %s", what, got, wanted)
		}
	}

	t.Run("upgrade: this binary first, the earlier binary in between", func(t *testing.T) {
		s := newScenario("upgrade")
		current(s, "follows the boot, reads day one", follow(head+day1))
		want(s, "this binary read day one", 1)
		old(s, "resumes, reads day two", resume(head+day1+day2))
		want(s, "the earlier binary read day two (it cannot tell it from day one)", 1)
		current(s, "resumes behind the earlier binary's checkpoint", resume(head+day1+day2+ph06Filler("12:30:00", "Later")))
		want(s, "this binary resumed (no epoch state for that position)", 1)
		rewind(s)
		if res := current(s, "reads the whole file again", resume(head+day1+day2+ph06Filler("12:31:00", "Later2"))); res.KillLines != 2 {
			t.Fatalf("the replay parsed %d kill lines, want 2", res.KillLines)
		}
		want(s, "this binary read the whole file: day two is stored now, once", 2)
		rewind(s)
		old(s, "reads the whole file again", resume(head+day1+day2+ph06Filler("12:32:00", "Later3")))
		want(s, "the earlier binary read the whole file", 2)
		rewind(s)
		current(s, "reads the whole file again", resume(head+day1+day2+ph06Filler("12:33:00", "Later4")))
		want(s, "this binary read the whole file once more", 2)
	})

	t.Run("the earlier binary stored day one", func(t *testing.T) {
		s := newScenario("oldfirst")
		old(s, "follows the boot, reads day one", follow(head+day1))
		want(s, "the earlier binary read day one", 1)
		current(s, "resumes, reads day two", resume(head+day1+day2))
		want(s, "this binary read day two without the epoch state", 1)
		rewind(s)
		current(s, "reads the whole file again", resume(head+day1+day2+ph06Filler("12:30:00", "Later")))
		want(s, "this binary read the whole file: day one's row has no epoch, nothing is added", 1)
		rewind(s)
		old(s, "reads the whole file again", resume(head+day1+day2+ph06Filler("12:31:00", "Later2")))
		want(s, "the earlier binary read the whole file", 1)
	})

	t.Run("rollback: this binary stored both days, the earlier binary takes over", func(t *testing.T) {
		s := newScenario("rollback")
		current(s, "follows the boot, reads both days", follow(head+day1+day2))
		want(s, "this binary read both days", 2)
		rewind(s)
		if res := old(s, "reads the whole file again", resume(head+day1+day2+ph06Filler("12:30:00", "Later"))); res.KillLines != 2 {
			t.Fatalf("the earlier binary parsed %d kill lines, want 2", res.KillLines)
		}
		want(s, "the earlier binary read the whole file", 2)
		old(s, "resumes, reads day three", resume(head+day1+day2+ph06Filler("12:30:00", "Later")+day3))
		want(s, "the earlier binary read day three (lost, as before the change)", 2)
		rewind(s)
		current(s, "re-upgrade: reads the whole file again", resume(head+day1+day2+ph06Filler("12:30:00", "Later")+day3+ph06Filler("12:40:00", "Later2")))
		want(s, "this binary read the whole file: day three is stored now, once", 3)
		rewind(s)
		old(s, "reads the whole file again", resume(head+day1+day2+ph06Filler("12:30:00", "Later")+day3+ph06Filler("12:41:00", "Later3")))
		want(s, "the earlier binary read the whole file once more", 3)
	})
}
