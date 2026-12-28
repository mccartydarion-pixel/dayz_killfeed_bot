package killfeed

import (
	"fmt"
	"testing"
	"time"
)

type sightingSink struct{ got []PresenceSighting }

func (s *sightingSink) ObservePresence(p PresenceSighting) { s.got = append(s.got, p) }

// Real log lines give sightings at the log's own time, once, and only when that time is known.
func TestPresenceSightingsFromTheLog(t *testing.T) {
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	local := func(d time.Duration) string { return start.Add(d - 5*time.Hour).Format("15:04:05") } // the server is at UTC-5
	file := "DayZServer_PS4_x64_" + start.Add(-5*time.Hour).Format("2006-01-02_15-04-05") + ".ADM"
	player := func(n string) string { return fmt.Sprintf(`Player "%s" (id=%s= pos=<7000.0, 1200.0, 8.0>)`, n, n) }
	lines := []string{
		local(time.Minute) + ` | Player "Ann" is connected (id=Ann=)`,
		local(5*time.Minute) + " | ##### PlayerList log: 2 players",
		local(5*time.Minute) + " | " + player("Ann"),
		local(5*time.Minute) + " | " + player("Bob"),
		local(5*time.Minute) + " | #####",
		local(10*time.Minute) + " | ##### PlayerList log: 2 players", // one entry is missing: proves nothing
		local(10*time.Minute) + " | " + player("Ann"),
		local(10*time.Minute) + " | #####",
		local(12*time.Minute) + ` | Player "Ann" (id=Ann= pos=<7000.0, 1200.0, 8.0>) has been disconnected`,
		local(15*time.Minute) + " | ##### PlayerList log: 0 players",
		local(15*time.Minute) + " | #####",
	}
	run := func(known bool) []PresenceSighting {
		sink := &sightingSink{}
		e := &Engine{parser: NewADMParser(), guildID: 3, serverID: 9, utcOffset: func() (int, bool) { return -300, known }}
		e.SetPresenceObserver(sink)
		for pass := 0; pass < 2; pass++ { // the second pass repeats every line
			for i, l := range lines {
				if _, err := e.processLineAt(l, file, int64(i+1)*100); err != nil {
					t.Fatal(err)
				}
			}
		}
		return sink.got
	}
	got := run(true)
	want := []struct {
		kind SightingKind
		n    int
		at   time.Duration
	}{{SightingJoined, 1, time.Minute}, {SightingListed, 2, 5 * time.Minute}, {SightingLeft, 1, 12 * time.Minute}, {SightingListed, 0, 15 * time.Minute}}
	if len(got) < len(want) {
		t.Fatalf("%+v", got)
	}
	for i, x := range want {
		if g := got[i]; g.Kind != x.kind || len(g.PlayerIDs) != x.n || !g.At.Equal(start.Add(x.at)) {
			t.Fatalf("sighting %d: %+v, want %+v at %s", i, g, x, start.Add(x.at))
		}
	}
	for _, g := range got[len(want):] {
		if g.Kind != SightingListed {
			t.Fatalf("a repeated line was reported: %+v", g)
		}
	}
	if got := run(false); len(got) != 0 {
		t.Fatalf("sightings without a known time: %+v", got)
	}
}
