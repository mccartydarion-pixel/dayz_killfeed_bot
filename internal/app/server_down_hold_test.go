package app

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/ownerops"
)

// A held-back alert leaves one line when it starts and one when it ends, whatever happens between.
func TestServerDownHoldIsLoggedOnceAtEachEnd(t *testing.T) {
	stopped := time.Date(2026, 12, 27, 18, 49, 0, 0, time.UTC)
	still := func(silent, answered time.Duration) ownerops.DownInput {
		now := stopped.Add(silent * time.Minute)
		in := ownerops.DownInput{Now: now, LastGrowth: stopped, LastListing: now}
		if answered > 0 {
			in.LastAnswer = stopped.Add(answered * time.Minute)
		}
		return in
	}
	blind := still(23, 23)
	blind.ListingFailed = true
	grown := ownerops.DownInput{Now: stopped.Add(34 * time.Minute), LastGrowth: stopped.Add(33 * time.Minute), LastListing: stopped.Add(34 * time.Minute)}

	for _, c := range []struct {
		name  string
		steps []ownerops.DownInput
		want  []string
		sends int
	}{
		{"late logs", []ownerops.DownInput{still(19, 19), still(20, 20), still(21, 21), blind, still(24, 22), grown, grown},
			[]string{"event=server_down_held server_id=39 guild_id=1 silent_s=1200 answer_age_s=0", "event=server_down_hold_ended server_id=39 guild_id=1 outcome=logs_resumed silent_s=1980"}, 0},
		{"the game stops answering", []ownerops.DownInput{still(20, 20), still(24, 20), still(25, 20)},
			[]string{"event=server_down_held", "event=server_down_hold_ended server_id=39 guild_id=1 outcome=alert_sent silent_s=1440"}, 2},
		{"an hour without a log byte", []ownerops.DownInput{still(59, 59), still(60, 60)},
			[]string{"event=server_down_held", "outcome=alert_sent silent_s=3600"}, 2},
		{"a real outage", []ownerops.DownInput{still(19, 4), still(20, 4), still(21, 4)}, nil, 2},
		{"an alert already open", []ownerops.DownInput{still(20, 0), still(25, 25)}, nil, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			var buf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
			defer slog.SetDefault(prev)
			tr := &fakeAlertTransport{}
			w := &serverDownWatch{guildID: 1, serverID: 39, notifier: newTestNotifier(tr)}
			for _, in := range c.steps {
				w.check(context.Background(), in)
			}
			var got []string
			for _, line := range strings.Split(buf.String(), "\n") {
				if strings.Contains(line, "event=server_down_h") {
					got = append(got, line)
				}
			}
			if len(got) != len(c.want) || len(tr.sends) != c.sends {
				t.Fatalf("lines=%q sends=%v", got, tr.sends)
			}
			for i, want := range c.want {
				if !strings.Contains(got[i], want) {
					t.Errorf("line %d = %q, want %q", i, got[i], want)
				}
			}
		})
	}
}
