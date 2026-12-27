package discord

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bwmarrin/discordgo"
)

// The guild object's channel references are read from Discord's raw response, including
// safety_alerts_channel_id, which discordgo v0.29.0's Guild struct does not carry.
func TestGuildProtectedChannelsReadsEveryGuildReference(t *testing.T) {
	var guildCalls atomic.Int32
	withFakeChannelsEndpoint(t, func(w http.ResponseWriter, r *http.Request) {
		guildCalls.Add(1)
		if r.Method != http.MethodGet {
			t.Errorf("the guild must only be read, got %s", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"g1","name":"x","features":["COMMUNITY"],
			"rules_channel_id":"c-rules","public_updates_channel_id":"c-updates","safety_alerts_channel_id":"c-safety",
			"system_channel_id":"c-rules","widget_channel_id":null,"afk_channel_id":"c-afk"}`))
	}, nil, nil)
	// A stale state cache must not be what answers.
	client := newTestClientWithGuild(t, &discordgo.Guild{ID: "g1", RulesChannelID: "stale-rules"})

	got, err := client.GuildProtectedChannels("g1")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"c-rules":   {ProtectedRulesChannel, ProtectedSystemChannel},
		"c-updates": {ProtectedPublicUpdatesChannel},
		"c-safety":  {ProtectedSafetyAlertsChannel},
		"c-afk":     {ProtectedAFKChannel},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("protected channels: got %v want %v", got, want)
	}
	if guildCalls.Load() != 1 {
		t.Fatalf("expected one guild GET, got %d", guildCalls.Load())
	}
}

func TestGuildProtectedChannelsFailsClosed(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"server error": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"code":50001,"message":"Missing Access"}`))
		},
		"another guild": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"id":"g2","rules_channel_id":"c-rules"}`))
		},
		"no guild id": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) },
		"not json":    func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`<html>`)) },
	}
	for name, handler := range cases {
		t.Run(name, func(t *testing.T) {
			withFakeChannelsEndpoint(t, handler, nil, nil)
			client := newTestClientWithGuild(t, &discordgo.Guild{ID: "g1"})
			got, err := client.GuildProtectedChannels("g1")
			if err == nil || got != nil {
				t.Fatalf("an unusable guild response must be an error, got %v, %v", got, err)
			}
		})
	}
}

func TestListAllGuildChannelsFreshBypassesStateCache(t *testing.T) {
	withFakeChannelsEndpoint(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"id":"c1","name":"rules","type":0,"parent_id":"cat"},{"id":"cat","name":"CAT","type":4}]`))
	}, nil)
	client := newTestClientWithGuild(t, &discordgo.Guild{ID: "g1", Channels: []*discordgo.Channel{{ID: "cached-only", GuildID: "g1"}}})
	got, err := client.ListAllGuildChannelsFresh("g1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "c1" || got[0].ParentID != "cat" || got[1].Type != discordgo.ChannelTypeGuildCategory {
		t.Fatalf("fresh listing: %+v", got)
	}
}

func TestListAllGuildChannelsFreshReportsFailure(t *testing.T) {
	withFakeChannelsEndpoint(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}, nil)
	client := newTestClientWithGuild(t, &discordgo.Guild{ID: "g1", Channels: []*discordgo.Channel{{ID: "cached-only", GuildID: "g1"}}})
	client.session.MaxRestRetries = 0
	if got, err := client.ListAllGuildChannelsFresh("g1"); err == nil {
		t.Fatalf("a failed listing must not fall back to the cache, got %+v", got)
	}
}

func TestChannelConfirmedGoneOnlyOnUnknownChannel(t *testing.T) {
	client := newTestClientWithGuild(t, nil)
	client.session.MaxRestRetries = 0

	gone, err := client.ChannelConfirmedGone(fmt.Sprintf("never-registered~%d", channelSeq.Add(1)))
	if err != nil || !gone {
		t.Fatalf("Unknown Channel (10003) is gone: %v, %v", gone, err)
	}

	present := testChannel(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"x","type":0}`))
	}), "present")
	if gone, err := client.ChannelConfirmedGone(present); err != nil || gone {
		t.Fatalf("an existing channel is not gone: %v, %v", gone, err)
	}

	for name, status := range map[string]int{"missing access": http.StatusForbidden, "outage": http.StatusBadGateway} {
		id := testChannel(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"code":50001,"message":"Missing Access"}`))
		}), "hidden")
		if gone, err := client.ChannelConfirmedGone(id); err == nil || gone {
			t.Fatalf("%s must not read as gone: %v, %v", name, gone, err)
		}
	}
}

// Discord's refusal is recognised by its structured code through the adapter's wrapped error.
func TestDeleteGuildChannelSurfacesCommunityRequiredRefusal(t *testing.T) {
	client := newTestClientWithGuild(t, nil)
	client.session.MaxRestRetries = 0
	var deletes atomic.Int32
	required := testChannel(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":50074,"message":"Cannot delete a channel required for community servers"}`))
	}), "rules")
	err := client.DeleteGuildChannel(required)
	if err == nil || !IsCommunityRequiredChannelError(err) {
		t.Fatalf("code 50074 must be recognised, got %v", err)
	}
	if deletes.Load() != 1 {
		t.Fatalf("the refused delete must not be retried, got %d DELETE calls", deletes.Load())
	}

	other := testChannel(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		// The message alone must not classify the error.
		_, _ = w.Write([]byte(`{"code":50013,"message":"Cannot delete a channel required for community servers"}`))
	}), "other")
	if err := client.DeleteGuildChannel(other); err == nil || IsCommunityRequiredChannelError(err) {
		t.Fatalf("another code is not the community refusal, got %v", err)
	}
	if IsCommunityRequiredChannelError(nil) || IsCommunityRequiredChannelError(errors.New("50074")) {
		t.Fatal("only a structured Discord error counts")
	}
	if !strings.Contains(err.Error(), "delete channel") {
		t.Fatalf("unexpected error text %q", err)
	}
}
