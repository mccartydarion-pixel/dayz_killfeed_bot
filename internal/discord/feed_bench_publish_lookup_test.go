//go:build feedbench

package discord

// Audit B05 measurement: what a slow route lookup in KillfeedPublisher.PublishKill
// costs the persistence queue. PublishKill runs in the kill-persisted hook, on the
// server's persistence goroutine. Synthetic only, like the harness beside it:
//
//	go test -tags feedbench -run TestFeedBenchPublishLookup -count=1 -v ./internal/discord
//
// The delay is the stimulus being measured (a fake lookup that takes that long on
// every call, i.e. a cache miss per kill, the worst case), not a synchronisation.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/killfeed"
)

type benchSlowRoutes struct {
	delay   map[int64]time.Duration
	channel map[int64]string
}

func (r benchSlowRoutes) Resolve(_ context.Context, _, serverID int64, _ string) (string, bool, error) {
	time.Sleep(r.delay[serverID])
	return r.channel[serverID], true, nil
}

func TestFeedBenchPublishLookup(t *testing.T) {
	const kills = 100
	for _, lookup := range []time.Duration{0, 2 * time.Millisecond, 25 * time.Millisecond} {
		for rep := 1; rep <= 3; rep++ {
			old := Deliveries
			Deliveries = &DeliveryLedger{}
			oldWindow := feedCoalesceWindow
			feedCoalesceWindow = 0
			api := newB05API()
			routes := benchSlowRoutes{delay: map[int64]time.Duration{101: lookup}, channel: map[int64]string{101: "chan-101", 102: "chan-102", 201: "chan-201"}}
			type srv struct {
				id, guild int64
				pq        *killfeed.PersistenceQueue
				feed      *RotatingFeed
				wall      time.Duration
			}
			servers := []*srv{{id: 101, guild: 1}, {id: 102, guild: 1}, {id: 201, guild: 2}}
			ctx, cancel := context.WithCancel(context.Background())
			feedCtx, stopFeeds := context.WithCancel(context.Background())
			var feedsDone, queuesDone, producers sync.WaitGroup
			for _, s := range servers {
				s := s
				b := newB05Server(api, routes, s.guild, s.id, FeedModeRotating, "")
				s.feed = b.feed
				s.pq = killfeed.NewPersistenceQueueWithServerID(&benchStore{latency: 200 * time.Microsecond}, s.guild, s.id, "svc")
				s.pq.SetKillPersistedHook(func(ev *killfeed.Event) { _ = b.publisher.PublishKill(ev) })
				feedsDone.Add(1)
				go func() { defer feedsDone.Done(); s.feed.Run(feedCtx) }()
				queuesDone.Add(1)
				go func() { defer queuesDone.Done(); s.pq.Run(ctx) }()
			}
			for _, s := range servers {
				s := s
				producers.Add(1)
				go func() {
					defer producers.Done()
					t0 := time.Now()
					for k := 0; k < kills; k++ {
						if err := s.pq.EnqueueAndWait(context.Background(), b05Kill(s.id, k)); err != nil {
							t.Errorf("server %d kill %d: %v", s.id, k, err)
						}
					}
					s.wall = time.Since(t0)
				}()
			}
			producers.Wait()
			cancel()
			for _, s := range servers {
				s.pq.Close()
			}
			queuesDone.Wait()
			stopFeeds()
			feedsDone.Wait()
			per := func(s *srv) time.Duration { return (s.wall / kills).Round(10 * time.Microsecond) }
			t.Logf("publish lookup %5s on server 101, rep %d | per kill committed: server 101 %8s, server 102 %8s, server 201 %8s | cards accepted %v",
				lookup, rep, per(servers[0]), per(servers[1]), per(servers[2]), api.channels())
			if got := api.channels(); got["chan-101"] != 50 || got["chan-102"] != 50 || got["chan-201"] != 50 || len(got) != 3 {
				t.Errorf("cards per channel = %v, want the display limit of 50 in each server's own channel", got)
			}
			Deliveries = old
			feedCoalesceWindow = oldWindow
		}
	}
}
