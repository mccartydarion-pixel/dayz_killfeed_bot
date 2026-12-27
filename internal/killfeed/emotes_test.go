package killfeed

import (
	"testing"
	"time"
)

type emoteSink struct{ got []EmoteObservation }

func (s *emoteSink) ObserveEmote(o EmoteObservation) { s.got = append(s.got, o) }

func TestParseEmote(t *testing.T) {
	p := NewADMParser()
	for line, want := range map[string]string{
		`16:36:00 | Player "Ceiyxe" (id=c003 pos=<7000.0, 1200.0, 8.0>) performed EmoteSalute`:                   "EmoteSalute",
		`16:36:00 | Player "Two Words#1234" (id=c003= pos=<7000.0, 1200.0, 8.0>) performed EmoteThumb with M4A1`: "EmoteThumb",
	} {
		ev, err := p.ParseLine(line)
		if err != nil || ev == nil || ev.Type != EventEmote || ev.Emote != want || ev.Player.ID == "" {
			t.Fatalf("%s: %+v %v", line, ev, err)
		}
	}
	for _, line := range []string{
		`16:36:00 | Player "A" (id=c003 pos=<1.0, 1.0, 8.0>) performed EmoteSuicide with M4A1`,
		`16:36:00 | Player "A" (id=c003 pos=<1.0, 1.0, 8.0>) performed EmoteVomit`,
		`16:36:00 | Player "A" (id=c003 pos=<1.0, 1.0, 8.0>) said performed EmoteSalute`,
		`16:36:00 | Player "A performed EmoteSalute" (id=c003 pos=<1.0, 1.0, 8.0>) placed Fence Kit`,
	} {
		if ev, _ := p.ParseLine(line); ev != nil && ev.Type == EventEmote {
			t.Fatalf("taken for a gesture: %s", line)
		}
	}
}

// A gesture reaches the observer and nothing else: no dedupe entry, no feed, no persistence.
func TestEmoteGoesOnlyToItsObserver(t *testing.T) {
	sink := &emoteSink{}
	e := &Engine{parser: NewADMParser(), guildID: 3, serverID: 9}
	e.SetEmoteObserver(sink)
	line := `16:36:00 | Player "Ceiyxe" (id=c003 pos=<7000.0, 1200.0, 8.0>) performed EmoteSalute`
	handled, err := e.processLineAt(line, "", 0)
	if !handled || err != nil || len(sink.got) != 1 {
		t.Fatalf("%v %v %+v", handled, err, sink.got)
	}
	o := sink.got[0]
	if o.GuildID != 3 || o.ServerID != 9 || o.DayZID != "c003" || o.Emote != "EmoteSalute" || o.Logged || time.Since(o.At) > time.Minute {
		t.Fatalf("%+v", o)
	}
	if e.dedupe != nil {
		t.Fatal("a gesture reached the deduplicator")
	}
}
