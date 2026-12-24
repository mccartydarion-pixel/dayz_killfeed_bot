package discord

import (
	"net/http"
	"sync"
	"testing"

	"github.com/bwmarrin/discordgo"
)

// TestCounterFaultedAndPermissionBlockedAgree pins the two named readers of the counter's
// permanent-fault flag (L04). They are the same answer under two names: Faulted gates Reconcile,
// PermissionBlocked feeds the online_counter_permission_blocked status field. Both are true for
// any permanent configuration fault (a 403 and a missing channel alike), false for a transient
// failure, and safe on a nil counter.
func TestCounterFaultedAndPermissionBlockedAgree(t *testing.T) {
	restErr := func(status int) error {
		return &discordgo.RESTError{Response: &http.Response{StatusCode: status}}
	}
	publish := func(err error) func(t *testing.T) *VoiceChannelCounter {
		return func(t *testing.T) *VoiceChannelCounter {
			c := newTestCounter(&countingNamer{err: err})
			t.Cleanup(c.Stop)
			c.Publish(known(3))
			c.flush()
			return c
		}
	}
	cases := []struct {
		name      string
		counter   func(t *testing.T) *VoiceChannelCounter
		want      bool
		wantClass string
	}{
		{name: "nil counter", counter: func(*testing.T) *VoiceChannelCounter { return nil }},
		{name: "new counter, nothing published", counter: func(*testing.T) *VoiceChannelCounter { return newTestCounter(&countingNamer{}) }},
		{name: "unbound counter", counter: func(*testing.T) *VoiceChannelCounter { return NewVoiceChannelCounter(&countingNamer{}, "") }},
		{name: "successful rename", counter: publish(nil)},
		{name: "403 on rename", counter: publish(restErr(403)), want: true, wantClass: CounterFaultMissingPermissions},
		{name: "missing channel (404 / 10003) on rename", counter: publish(unknownChannelErr()), want: true, wantClass: CounterFaultUnknownChannel},
		{name: "missing channel (plain 404) on rename", counter: publish(restErr(404)), want: true, wantClass: CounterFaultUnknownChannel},
		{name: "transient 502 on rename", counter: publish(restErr(502))},
		{name: "missing channel found by Reconcile", counter: func(t *testing.T) *VoiceChannelCounter {
			c := newTestCounter(&countingNamer{err: unknownChannelErr()})
			if err := c.Reconcile(known(2)); err == nil {
				t.Fatal("expected the reconcile read to fail")
			}
			return c
		}, want: true, wantClass: CounterFaultUnknownChannel},
		{name: "403, then the same channel bound again", counter: func(t *testing.T) *VoiceChannelCounter {
			c := publish(restErr(403))(t)
			c.SetChannelID("vc-1")
			return c
		}, want: true, wantClass: CounterFaultMissingPermissions},
		{name: "403, then a different channel bound", counter: func(t *testing.T) *VoiceChannelCounter {
			c := publish(restErr(403))(t)
			c.SetChannelID("vc-2")
			return c
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.counter(t)
			faulted, blocked := c.Faulted(), c.PermissionBlocked()
			class := c.Health().FaultClass
			t.Logf("Faulted=%v PermissionBlocked=%v FaultClass=%q", faulted, blocked, class)
			if faulted != tc.want || blocked != tc.want {
				t.Fatalf("Faulted=%v PermissionBlocked=%v, want both %v", faulted, blocked, tc.want)
			}
			if class != tc.wantClass {
				t.Fatalf("FaultClass=%q, want %q", class, tc.wantClass)
			}
		})
	}
}

// Both readers take the counter's lock once each and may be called from any goroutine while the
// counter publishes; a reader that locked twice would hang here.
func TestCounterFaultReadersConcurrentWithPublish(t *testing.T) {
	c := newTestCounter(&countingNamer{})
	t.Cleanup(c.Stop)
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				switch g {
				case 0:
					c.Publish(known(i))
					c.flush()
				case 1:
					_ = c.Faulted()
				case 2:
					_ = c.PermissionBlocked()
				default:
					_ = c.Reconcile(known(i))
				}
			}
		}(g)
	}
	wg.Wait()
	if c.Faulted() || c.PermissionBlocked() {
		t.Fatal("no fault was injected")
	}
}
