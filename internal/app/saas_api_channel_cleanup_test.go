package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The pre-existing cleanup tests' guild fake (saas_channel_layout_v2_test.go) as a guild with no
// protected channel, where a channel that is not listed is confirmed gone.
func (f *cleanupGuildFake) ListAllGuildChannelsFresh(guildID string) ([]discord.RawGuildChannel, error) {
	kept := []discord.RawGuildChannel{}
	for _, ch := range f.channels {
		if !slices.Contains(f.deleted, ch.ID) {
			kept = append(kept, ch)
		}
	}
	return kept, nil
}
func (f *cleanupGuildFake) GuildProtectedChannels(string) (map[string][]string, error) {
	return map[string][]string{}, nil
}
func (f *cleanupGuildFake) ChannelConfirmedGone(id string) (bool, error) {
	for _, ch := range f.channels {
		if ch.ID == id {
			return false, nil
		}
	}
	return true, nil
}

// discordRefusal is a structured Discord REST error with the given JSON error code.
func discordRefusal(status, code int, message string) error {
	return fmt.Errorf("delete channel: %w", &discordgo.RESTError{
		Response:     &http.Response{StatusCode: status, Status: http.StatusText(status)},
		ResponseBody: []byte(fmt.Sprintf(`{"code":%d,"message":%q}`, code, message)),
		Message:      &discordgo.APIErrorMessage{Code: code, Message: message},
	})
}

// p23Guild is a fake Discord server for the cleanup: channels, the guild object's channel
// references, and scripted failures. It never talks to Discord.
type p23Guild struct {
	channels  []discord.RawGuildChannel // the fresh (REST) listing
	cached    []discord.RawGuildChannel // the cached listing the preview reads; nil = same as channels
	protected map[string][]string

	listErr       error
	protectedErr  error
	goneErr       error
	stillExists   map[string]bool          // unlisted channels a direct lookup still finds
	deleteErr     map[string]error         // scripted delete failures
	beforeDelete  func(id string)          // runs when a delete arrives, before it is answered
	afterProtectN func(n int, g *p23Guild) // runs after the n-th protection read

	calls          []string // every call, in order
	deleteAttempts []string
	deleted        []string
	protectedReads int
}

func (g *p23Guild) ListAllGuildChannels(string) ([]discord.RawGuildChannel, error) {
	g.calls = append(g.calls, "list-cached")
	if g.listErr != nil {
		return nil, g.listErr
	}
	if g.cached != nil {
		return g.cached, nil
	}
	return g.channels, nil
}

func (g *p23Guild) ListAllGuildChannelsFresh(string) ([]discord.RawGuildChannel, error) {
	g.calls = append(g.calls, "list-fresh")
	if g.listErr != nil {
		return nil, g.listErr
	}
	return g.channels, nil
}

func (g *p23Guild) GuildProtectedChannels(string) (map[string][]string, error) {
	g.calls = append(g.calls, "protected")
	g.protectedReads++
	if g.protectedErr != nil {
		return nil, g.protectedErr
	}
	out := map[string][]string{}
	for id, why := range g.protected {
		out[id] = append([]string(nil), why...)
	}
	if g.afterProtectN != nil {
		g.afterProtectN(g.protectedReads, g)
	}
	return out, nil
}

func (g *p23Guild) ChannelConfirmedGone(id string) (bool, error) {
	g.calls = append(g.calls, "gone:"+id)
	if g.goneErr != nil {
		return false, g.goneErr
	}
	return !g.stillExists[id], nil
}

func (g *p23Guild) DeleteGuildChannel(id string) error {
	g.calls = append(g.calls, "delete:"+id)
	g.deleteAttempts = append(g.deleteAttempts, id)
	if g.beforeDelete != nil {
		g.beforeDelete(id)
	}
	if err := g.deleteErr[id]; err != nil {
		return err
	}
	kept := g.channels[:0:0]
	for _, ch := range g.channels {
		if ch.ID != id {
			kept = append(kept, ch)
		}
	}
	g.channels = kept
	g.deleted = append(g.deleted, id)
	return nil
}

func skippedByID(resp CleanupRetiredChannelsResponse) map[string]CleanupSkippedChannel {
	out := map[string]CleanupSkippedChannel{}
	for _, s := range resp.Skipped {
		out[s.ChannelID] = s
	}
	return out
}

func textChannel(id, name string) discord.RawGuildChannel {
	return discord.RawGuildChannel{ID: id, Name: name, Type: discordgo.ChannelTypeGuildText}
}

// communityFixture: a Community server where Champion's retired channels include the server's
// rules channel, its community-updates channel and one ordinary retired test channel.
func communityFixture() (*retiredStoreFake, *p23Guild) {
	store := &retiredStoreFake{rows: []repository.RetiredChannel{
		{ChannelID: "c-rules", Kind: "CHANNEL", Source: "ROUTE", FormerRoutes: []string{"SERVER_STATUS"}},
		{ChannelID: "c-updates", Kind: "CHANNEL", Source: "LEGACY_SETUP", LegacyField: "ADMMonitorChannelID"},
		{ChannelID: "c-test", Kind: "CHANNEL", Source: "LEGACY_SETUP", LegacyField: "DeathChannelID"},
	}}
	guild := &p23Guild{
		channels:  []discord.RawGuildChannel{textChannel("c-rules", "old-status"), textChannel("c-updates", "old-admin"), textChannel("c-test", "retired-test"), textChannel("customer", "general")},
		protected: map[string][]string{"c-rules": {discord.ProtectedRulesChannel}, "c-updates": {discord.ProtectedPublicUpdatesChannel, discord.ProtectedSafetyAlertsChannel}},
	}
	return store, guild
}

// A rules or updates channel of the server is never sent a delete; the explicitly selected
// retired test channel next to it is deleted.
func TestP23CleanupKeepsGuildProtectedChannels(t *testing.T) {
	store, guild := communityFixture()
	resp, clear, err := cleanupRetired(context.Background(), store, guild, 1, 2, "g", []string{"c-rules", "c-updates", "c-test"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(guild.deleteAttempts, []string{"c-test"}) {
		t.Fatalf("delete calls: got %v, want only the retired test channel", guild.deleteAttempts)
	}
	if len(resp.Deleted) != 1 || resp.Deleted[0].ChannelID != "c-test" || resp.Deleted[0].ChannelName != "retired-test" {
		t.Fatalf("deleted: %+v", resp.Deleted)
	}
	skipped := skippedByID(resp)
	if s := skipped["c-rules"]; s.Reason != "PROTECTED" || !reflect.DeepEqual(s.Protection, []string{"RULES"}) || s.ChannelName != "old-status" {
		t.Fatalf("rules channel: %+v", s)
	}
	if s := skipped["c-updates"]; s.Reason != "PROTECTED" || !reflect.DeepEqual(s.Protection, []string{"PUBLIC_UPDATES", "SAFETY_ALERTS"}) {
		t.Fatalf("updates channel: %+v", s)
	}
	// A kept channel keeps its record and its legacy pointer.
	if !reflect.DeepEqual(store.forgotten, []string{"c-test"}) || !reflect.DeepEqual(clear, []string{"DeathChannelID"}) {
		t.Fatalf("only the deleted channel's record and pointer may go: forgotten %v, cleared %v", store.forgotten, clear)
	}
}

// Every guild-referenced kind is protected by its ID, whatever the channel is called.
func TestP23CleanupProtectionIsByReferenceNotName(t *testing.T) {
	kinds := []string{discord.ProtectedRulesChannel, discord.ProtectedPublicUpdatesChannel, discord.ProtectedSafetyAlertsChannel,
		discord.ProtectedSystemChannel, discord.ProtectedWidgetChannel, discord.ProtectedAFKChannel}
	for _, kind := range kinds {
		store := &retiredStoreFake{rows: []repository.RetiredChannel{
			{ChannelID: "plain", Kind: "CHANNEL", Source: "ROUTE"},
			{ChannelID: "named", Kind: "CHANNEL", Source: "ROUTE"},
		}}
		// "plain" has an unremarkable name and is referenced; "named" is called rules but nothing points at it.
		guild := &p23Guild{channels: []discord.RawGuildChannel{textChannel("plain", "old-killfeed"), textChannel("named", "rules")},
			protected: map[string][]string{"plain": {kind}}}
		resp, _, err := cleanupRetired(context.Background(), store, guild, 1, 2, "g", []string{"plain", "named"})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(guild.deleteAttempts, []string{"named"}) {
			t.Fatalf("%s: delete calls %v", kind, guild.deleteAttempts)
		}
		if s := skippedByID(resp)["plain"]; s.Reason != "PROTECTED" || !reflect.DeepEqual(s.Protection, []string{kind}) {
			t.Fatalf("%s: %+v", kind, s)
		}
	}
}

// The preview and the confirmation give the same answer for the same server state.
func TestP23PreviewAndConfirmationAgree(t *testing.T) {
	store, guild := communityFixture()
	store.rows = append(store.rows,
		repository.RetiredChannel{ChannelID: "c-routed", Kind: "CHANNEL", Source: "ROUTE"},
		repository.RetiredChannel{ChannelID: "cat-busy", Kind: "CATEGORY", Source: "ROUTE"},
		repository.RetiredChannel{ChannelID: "cat-old", Kind: "CATEGORY", Source: "ROUTE"},
		repository.RetiredChannel{ChannelID: "c-in-old", Kind: "CHANNEL", Source: "ROUTE"},
		repository.RetiredChannel{ChannelID: "c-wrong-kind", Kind: "CATEGORY", Source: "ROUTE"},
	)
	store.referenced = map[string]bool{"c-routed": true}
	guild.channels = append(guild.channels,
		textChannel("c-routed", "in-use"),
		discord.RawGuildChannel{ID: "cat-busy", Name: "BUSY", Type: discordgo.ChannelTypeGuildCategory},
		discord.RawGuildChannel{ID: "customer-in-cat", Name: "theirs", Type: discordgo.ChannelTypeGuildText, ParentID: "cat-busy"},
		discord.RawGuildChannel{ID: "cat-old", Name: "OLD", Type: discordgo.ChannelTypeGuildCategory},
		discord.RawGuildChannel{ID: "c-in-old", Name: "old-feed", Type: discordgo.ChannelTypeGuildText, ParentID: "cat-old"},
		textChannel("c-wrong-kind", "not-a-category"),
	)

	preview := previewRetirables(context.Background(), store, guild.ListAllGuildChannels, guild, 1, 2, "g", true)
	if len(guild.deleteAttempts) != 0 {
		t.Fatalf("a preview never deletes, got %v", guild.deleteAttempts)
	}
	blocked := map[string]string{}
	var selectable, all []string
	for _, item := range preview {
		blocked[item.ChannelID] = item.Blocked
		all = append(all, item.ChannelID)
		if item.Blocked == "" {
			selectable = append(selectable, item.ChannelID)
		}
		if !item.ManagedByChampion {
			t.Fatalf("%s must be Champion-managed", item.ChannelID)
		}
	}
	wantBlocked := map[string]string{"c-rules": "PROTECTED", "c-updates": "PROTECTED", "c-test": "", "cat-busy": "NOT_EMPTY", "cat-old": "", "c-in-old": "", "c-wrong-kind": "NOT_RETIRABLE"}
	if !reflect.DeepEqual(blocked, wantBlocked) {
		t.Fatalf("preview: got %v want %v", blocked, wantBlocked)
	}
	// A referenced channel is not retirable any more: its record is forgotten, as before.
	if !reflect.DeepEqual(store.forgotten, []string{"c-routed"}) {
		t.Fatalf("forgotten by preview: %v", store.forgotten)
	}
	store.rows = rowsWithout(store.rows, "c-routed")
	store.forgotten = nil

	// Confirming everything the preview listed deletes exactly what it called selectable.
	resp, _, err := cleanupRetired(context.Background(), store, guild, 1, 2, "g", all)
	if err != nil {
		t.Fatal(err)
	}
	var deleted []string
	for _, d := range resp.Deleted {
		deleted = append(deleted, d.ChannelID)
	}
	if !sameSet(deleted, selectable) || !sameSet(guild.deleteAttempts, selectable) {
		t.Fatalf("deleted %v, delete calls %v, preview said selectable %v", deleted, guild.deleteAttempts, selectable)
	}
	for id, reason := range wantBlocked {
		if reason != "" && skippedByID(resp)[id].Reason != reason {
			t.Fatalf("%s: preview said %s, confirmation said %+v", id, reason, skippedByID(resp)[id])
		}
	}
}

func rowsWithout(rows []repository.RetiredChannel, id string) []repository.RetiredChannel {
	var out []repository.RetiredChannel
	for _, r := range rows {
		if r.ChannelID != id {
			out = append(out, r)
		}
	}
	return out
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[string]int{}
	for _, v := range a {
		seen[v]++
	}
	for _, v := range b {
		seen[v]--
	}
	for _, n := range seen {
		if n != 0 {
			return false
		}
	}
	return true
}

// Which channels a server's settings use is shown to its managers only.
func TestP23PreviewHidesProtectionFromNonManagers(t *testing.T) {
	store, guild := communityFixture()
	viewer := previewRetirables(context.Background(), store, guild.ListAllGuildChannels, guild, 1, 2, "g", false)
	if len(viewer) != 1 || viewer[0].ChannelID != "c-test" || viewer[0].Blocked != "" || viewer[0].Protection != nil {
		t.Fatalf("a non-manager sees only the unprotected channel, got %+v", viewer)
	}
	manager := previewRetirables(context.Background(), store, guild.ListAllGuildChannels, guild, 1, 2, "g", true)
	if len(manager) != 3 || manager[0].Blocked != "PROTECTED" || !reflect.DeepEqual(manager[0].Protection, []string{"RULES"}) {
		t.Fatalf("a manager is told why, got %+v", manager)
	}
	raw, _ := json.Marshal(manager[2])
	if strings.Contains(string(raw), "blocked") || strings.Contains(string(raw), "protection") {
		t.Fatalf("a selectable channel carries no new field (old clients): %s", raw)
	}
}

// The server makes a retired channel its rules channel after the preview: the confirmation reads
// Discord again and sends no delete.
func TestP23ProtectionChangedAfterPreview(t *testing.T) {
	store, guild := communityFixture()
	guild.protected = map[string][]string{}
	preview := previewRetirables(context.Background(), store, guild.ListAllGuildChannels, guild, 1, 2, "g", true)
	for _, item := range preview {
		if item.Blocked != "" {
			t.Fatalf("nothing is protected yet: %+v", item)
		}
	}
	guild.protected = map[string][]string{"c-test": {discord.ProtectedRulesChannel}}
	guild.calls = nil

	resp, clear, err := cleanupRetired(context.Background(), store, guild, 1, 2, "g", []string{"c-test"})
	if err != nil {
		t.Fatal(err)
	}
	if len(guild.deleteAttempts) != 0 || len(resp.Deleted) != 0 {
		t.Fatalf("no delete for a channel that became protected: calls %v, deleted %+v", guild.deleteAttempts, resp.Deleted)
	}
	if s := skippedByID(resp)["c-test"]; s.Reason != "PROTECTED" || !reflect.DeepEqual(s.Protection, []string{"RULES"}) {
		t.Fatalf("got %+v", s)
	}
	if len(store.forgotten) != 0 || len(clear) != 0 {
		t.Fatalf("the channel's record and pointer stay: %v %v", store.forgotten, clear)
	}
}

// Protection is read from Discord again before each deletion, after every other check, and the
// delete is the very next call.
func TestP23ProtectionIsRecheckedImmediatelyBeforeEachDelete(t *testing.T) {
	store := &retiredStoreFake{rows: []repository.RetiredChannel{
		{ChannelID: "a", Kind: "CHANNEL", Source: "ROUTE"},
		{ChannelID: "b", Kind: "CHANNEL", Source: "ROUTE"},
	}}
	guild := &p23Guild{channels: []discord.RawGuildChannel{textChannel("a", "a"), textChannel("b", "b")}, protected: map[string][]string{}}
	// While "a" is being deleted, the owner makes "b" the community-updates channel.
	guild.beforeDelete = func(id string) {
		if id == "a" {
			guild.protected["b"] = []string{discord.ProtectedPublicUpdatesChannel}
		}
	}
	resp, _, err := cleanupRetired(context.Background(), store, guild, 1, 2, "g", []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"list-fresh", "protected", "delete:a", "protected"}
	if !reflect.DeepEqual(guild.calls, want) {
		t.Fatalf("calls: got %v want %v", guild.calls, want)
	}
	if s := skippedByID(resp)["b"]; s.Reason != "PROTECTED" {
		t.Fatalf("b became protected mid-run: %+v", s)
	}
}

// Discord refuses with code 50074 because the setting changed between the last check and the
// delete: reported as protected, nothing deleted, nothing forgotten, no second attempt.
func TestP23CommunityRequiredRefusal(t *testing.T) {
	store, guild := communityFixture()
	guild.protected = map[string][]string{}
	guild.deleteErr = map[string]error{"c-updates": discordRefusal(http.StatusBadRequest, 50074, "Cannot delete a channel required for community servers")}

	resp, clear, err := cleanupRetired(context.Background(), store, guild, 1, 2, "g", []string{"c-updates"})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Deleted) != 0 || len(guild.deleted) != 0 {
		t.Fatalf("a refused delete is not a deletion: %+v", resp.Deleted)
	}
	if !reflect.DeepEqual(guild.deleteAttempts, []string{"c-updates"}) {
		t.Fatalf("the refused delete must be sent once and never retried, got %v", guild.deleteAttempts)
	}
	s := skippedByID(resp)["c-updates"]
	if s.Reason != "PROTECTED" || !reflect.DeepEqual(s.Protection, []string{"COMMUNITY_REQUIRED"}) || s.ChannelName != "old-admin" {
		t.Fatalf("got %+v", s)
	}
	if len(store.forgotten) != 0 || len(clear) != 0 {
		t.Fatalf("the channel's record and legacy pointer must stay: forgotten %v, cleared %v", store.forgotten, clear)
	}

	// Another failure keeps its old, generic result.
	store2, guild2 := communityFixture()
	guild2.protected = map[string][]string{}
	guild2.deleteErr = map[string]error{"c-test": discordRefusal(http.StatusForbidden, 50013, "Missing Permissions"), "c-rules": errors.New("timeout")}
	resp2, _, err := cleanupRetired(context.Background(), store2, guild2, 1, 2, "g", []string{"c-test", "c-rules"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"c-test", "c-rules"} {
		if s := skippedByID(resp2)[id]; s.Reason != "DISCORD_ERROR" || s.Protection != nil {
			t.Fatalf("%s: %+v", id, s)
		}
	}
	if len(store2.forgotten) != 0 {
		t.Fatalf("a failed delete forgets nothing: %v", store2.forgotten)
	}
}

// When the guild cannot be read, protection is unknown: nothing is deleted.
func TestP23GuildLookupFailureDeletesNothing(t *testing.T) {
	store, guild := communityFixture()
	guild.protectedErr = errors.New("fetch guild: HTTP 503")
	resp, clear, err := cleanupRetired(context.Background(), store, guild, 1, 2, "g", []string{"c-rules", "c-updates", "c-test"})
	if err != nil {
		t.Fatal(err)
	}
	if len(guild.deleteAttempts) != 0 || len(resp.Deleted) != 0 {
		t.Fatalf("no delete while protection is unverifiable: %v", guild.deleteAttempts)
	}
	for _, id := range []string{"c-rules", "c-updates", "c-test"} {
		if s := skippedByID(resp)[id]; s.Reason != "UNVERIFIED" {
			t.Fatalf("%s: %+v", id, s)
		}
	}
	if len(store.forgotten) != 0 || len(clear) != 0 {
		t.Fatalf("nothing may be forgotten: %v %v", store.forgotten, clear)
	}

	preview := previewRetirables(context.Background(), store, guild.ListAllGuildChannels, guild, 1, 2, "g", true)
	if len(preview) != 3 {
		t.Fatalf("the channels stay listed: %+v", preview)
	}
	for _, item := range preview {
		if item.Blocked != "UNVERIFIED" {
			t.Fatalf("preview must not offer %s while protection is unknown: %+v", item.ChannelID, item)
		}
	}
	// A verifier that cannot answer at all (no guard) is the same.
	for _, item := range previewRetirables(context.Background(), store, guild.ListAllGuildChannels, nil, 1, 2, "g", true) {
		if item.Blocked != "UNVERIFIED" {
			t.Fatalf("no guard: %+v", item)
		}
	}
}

// A failed channel listing is an error, as before, and deletes nothing.
func TestP23ListingFailureDeletesNothing(t *testing.T) {
	store, guild := communityFixture()
	guild.listErr = errors.New("fetch guild channels: HTTP 502")
	resp, _, err := cleanupRetired(context.Background(), store, guild, 1, 2, "g", []string{"c-test"})
	if err == nil {
		t.Fatal("a failed listing is an error")
	}
	if len(guild.deleteAttempts) != 0 || len(resp.Deleted) != 0 || len(store.forgotten) != 0 {
		t.Fatalf("nothing may happen: %v %v", guild.deleteAttempts, store.forgotten)
	}
	if got := previewRetirables(context.Background(), store, guild.ListAllGuildChannels, guild, 1, 2, "g", true); len(got) != 0 || len(store.forgotten) != 0 {
		t.Fatalf("preview on a failed listing: %+v, forgotten %v", got, store.forgotten)
	}
}

// A channel missing from a listing is not proof it was deleted: its record and legacy pointer
// stay unless Discord itself answers Unknown Channel.
func TestP23IncompleteListingIsNotProofOfDeletion(t *testing.T) {
	store, guild := communityFixture()
	guild.protected = map[string][]string{}
	full := guild.channels
	guild.channels = []discord.RawGuildChannel{textChannel("customer", "general")} // an incomplete listing
	guild.stillExists = map[string]bool{"c-rules": true, "c-updates": true, "c-test": true}

	resp, clear, err := cleanupRetired(context.Background(), store, guild, 1, 2, "g", []string{"c-test", "c-updates"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"c-test", "c-updates"} {
		if s := skippedByID(resp)[id]; s.Reason != "UNVERIFIED" {
			t.Fatalf("%s: %+v", id, s)
		}
	}
	if len(store.forgotten) != 0 || len(clear) != 0 || len(guild.deleteAttempts) != 0 {
		t.Fatalf("an unlisted channel keeps its record and pointer: forgotten %v, cleared %v, deletes %v", store.forgotten, clear, guild.deleteAttempts)
	}
	if got := previewRetirables(context.Background(), store, guild.ListAllGuildChannels, guild, 1, 2, "g", true); len(got) != 0 || len(store.forgotten) != 0 {
		t.Fatalf("preview: an unlisted channel is not offered and not forgotten: %+v, %v", got, store.forgotten)
	}

	// The lookup itself failing (hidden channel, outage) is not proof either.
	guild.stillExists = nil
	guild.goneErr = errors.New("look up channel: HTTP 403 Missing Access")
	resp, clear, _ = cleanupRetired(context.Background(), store, guild, 1, 2, "g", []string{"c-test"})
	if s := skippedByID(resp)["c-test"]; s.Reason != "UNVERIFIED" || len(store.forgotten) != 0 || len(clear) != 0 {
		t.Fatalf("lookup failure: %+v, forgotten %v, cleared %v", s, store.forgotten, clear)
	}
	_ = previewRetirables(context.Background(), store, guild.ListAllGuildChannels, guild, 1, 2, "g", true)
	if len(store.forgotten) != 0 {
		t.Fatalf("preview forgot a channel on a failed lookup: %v", store.forgotten)
	}

	// Discord's own Unknown Channel is: the old GONE handling applies.
	guild.goneErr = nil
	resp, clear, _ = cleanupRetired(context.Background(), store, guild, 1, 2, "g", []string{"c-test"})
	if s := skippedByID(resp)["c-test"]; s.Reason != "GONE" || !reflect.DeepEqual(store.forgotten, []string{"c-test"}) || !reflect.DeepEqual(clear, []string{"DeathChannelID"}) {
		t.Fatalf("confirmed gone: %+v, forgotten %v, cleared %v", s, store.forgotten, clear)
	}
	guild.channels = full
}

// The preview spends a bounded number of direct lookups on unlisted channels.
func TestP23PreviewBoundsGoneLookups(t *testing.T) {
	store := &retiredStoreFake{}
	for i := 0; i < 12; i++ {
		store.rows = append(store.rows, repository.RetiredChannel{ChannelID: fmt.Sprintf("old-%d", i), Kind: "CHANNEL", Source: "ROUTE"})
	}
	guild := &p23Guild{channels: []discord.RawGuildChannel{}}
	_ = previewRetirables(context.Background(), store, guild.ListAllGuildChannels, guild, 1, 2, "g", true)
	lookups := 0
	for _, c := range guild.calls {
		if strings.HasPrefix(c, "gone:") {
			lookups++
		}
	}
	if lookups != maxGoneChecksPerPreview || len(store.forgotten) != maxGoneChecksPerPreview {
		t.Fatalf("lookups %d, forgotten %d, want %d each", lookups, len(store.forgotten), maxGoneChecksPerPreview)
	}
	if guild.protectedReads != 0 {
		t.Fatalf("no protection read is needed when nothing is listed, got %d", guild.protectedReads)
	}
}

// A referenced route, a non-empty category and a channel that is not Champion's are refused
// before Discord is asked to delete anything, whatever the server's settings say.
func TestP23ExistingRefusalsStillHold(t *testing.T) {
	store := &retiredStoreFake{rows: []repository.RetiredChannel{
		{ChannelID: "routed", Kind: "CHANNEL", Source: "ROUTE"},
		{ChannelID: "cat", Kind: "CATEGORY", Source: "LEGACY_SETUP", LegacyField: "CategoryID"},
	}, referenced: map[string]bool{"routed": true}}
	guild := &p23Guild{channels: []discord.RawGuildChannel{
		textChannel("routed", "killfeed"),
		{ID: "cat", Name: "CHAMPION", Type: discordgo.ChannelTypeGuildCategory},
		{ID: "foreign", Name: "general", Type: discordgo.ChannelTypeGuildText, ParentID: "cat"},
	}, protected: map[string][]string{}}
	resp, clear, err := cleanupRetired(context.Background(), store, guild, 1, 2, "g", []string{"routed", "cat", "foreign", "other-guild-channel"})
	if err != nil {
		t.Fatal(err)
	}
	if len(guild.deleteAttempts) != 0 || len(resp.Deleted) != 0 || len(clear) != 0 || len(store.forgotten) != 0 {
		t.Fatalf("nothing may be deleted: %v", guild.deleteAttempts)
	}
	want := map[string]string{"routed": "REFERENCED", "cat": "NOT_EMPTY", "foreign": "NOT_RETIRABLE", "other-guild-channel": "NOT_RETIRABLE"}
	for id, reason := range want {
		if got := skippedByID(resp)[id].Reason; got != reason {
			t.Fatalf("%s: got %q want %s", id, got, reason)
		}
	}
	if guild.protectedReads != 0 {
		t.Fatalf("no protection read is spent on a channel another check already keeps, got %d", guild.protectedReads)
	}
}

// Repeating a request never deletes twice and never re-sends a delete Discord refused for a
// channel the server now shows as protected.
func TestP23RepeatedRequest(t *testing.T) {
	store, guild := communityFixture()
	ids := []string{"c-test", "c-test", " c-test "}
	first, _, err := cleanupRetired(context.Background(), store, guild, 1, 2, "g", ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Deleted) != 1 || !reflect.DeepEqual(guild.deleteAttempts, []string{"c-test"}) {
		t.Fatalf("one delete for a channel named three times: %+v, calls %v", first.Deleted, guild.deleteAttempts)
	}
	// The record is gone (the store fake keeps rows, so drop it as the repository would).
	store.rows = rowsWithout(store.rows, "c-test")
	second, _, err := cleanupRetired(context.Background(), store, guild, 1, 2, "g", []string{"c-test"})
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Deleted) != 0 || len(guild.deleteAttempts) != 1 || skippedByID(second)["c-test"].Reason != "NOT_RETIRABLE" {
		t.Fatalf("the repeat must do nothing: %+v, calls %v", second, guild.deleteAttempts)
	}

	// The same request arriving while the record still exists but the channel is already gone.
	store3 := &retiredStoreFake{rows: []repository.RetiredChannel{{ChannelID: "c-test", Kind: "CHANNEL", Source: "ROUTE"}}}
	third, _, _ := cleanupRetired(context.Background(), store3, guild, 1, 2, "g", []string{"c-test"})
	if len(third.Deleted) != 0 || len(guild.deleteAttempts) != 1 || skippedByID(third)["c-test"].Reason != "GONE" {
		t.Fatalf("already deleted: %+v, calls %v", third, guild.deleteAttempts)
	}

	// Two requests race: the second one's delete is answered Unknown Channel.
	store4 := &retiredStoreFake{rows: []repository.RetiredChannel{{ChannelID: "raced", Kind: "CHANNEL", Source: "LEGACY_SETUP", LegacyField: "KillfeedChannelID"}}}
	guild4 := &p23Guild{channels: []discord.RawGuildChannel{textChannel("raced", "old")}, protected: map[string][]string{},
		deleteErr: map[string]error{"raced": discordRefusal(http.StatusNotFound, 10003, "Unknown Channel")}}
	fourth, clear, _ := cleanupRetired(context.Background(), store4, guild4, 1, 2, "g", []string{"raced"})
	if len(fourth.Deleted) != 0 || skippedByID(fourth)["raced"].Reason != "GONE" || !reflect.DeepEqual(clear, []string{"KillfeedChannelID"}) {
		t.Fatalf("lost race: %+v, cleared %v", fourth, clear)
	}

	// After a 50074 refusal the server shows the channel as required: a repeat sends no delete.
	store5, guild5 := communityFixture()
	guild5.protected = map[string][]string{}
	guild5.deleteErr = map[string]error{"c-updates": discordRefusal(http.StatusBadRequest, 50074, "Cannot delete a channel required for community servers")}
	if _, _, err := cleanupRetired(context.Background(), store5, guild5, 1, 2, "g", []string{"c-updates"}); err != nil {
		t.Fatal(err)
	}
	guild5.protected = map[string][]string{"c-updates": {discord.ProtectedPublicUpdatesChannel}}
	again, _, _ := cleanupRetired(context.Background(), store5, guild5, 1, 2, "g", []string{"c-updates"})
	if len(guild5.deleteAttempts) != 1 || skippedByID(again)["c-updates"].Reason != "PROTECTED" {
		t.Fatalf("repeat after refusal: calls %v, %+v", guild5.deleteAttempts, again.Skipped)
	}
}

// A category whose only channel is protected is itself kept (it is not empty), in preview and
// in confirmation.
func TestP23CategoryHoldingProtectedChannelIsKept(t *testing.T) {
	store := &retiredStoreFake{rows: []repository.RetiredChannel{
		{ChannelID: "cat", Kind: "CATEGORY", Source: "ROUTE"},
		{ChannelID: "rules", Kind: "CHANNEL", Source: "ROUTE"},
		{ChannelID: "feed", Kind: "CHANNEL", Source: "ROUTE"},
	}}
	guild := &p23Guild{channels: []discord.RawGuildChannel{
		{ID: "cat", Name: "CHAMPION", Type: discordgo.ChannelTypeGuildCategory},
		{ID: "rules", Name: "old-status", Type: discordgo.ChannelTypeGuildText, ParentID: "cat"},
		{ID: "feed", Name: "old-feed", Type: discordgo.ChannelTypeGuildText, ParentID: "cat"},
	}, protected: map[string][]string{"rules": {discord.ProtectedRulesChannel}}}

	blocked := map[string]string{}
	for _, item := range previewRetirables(context.Background(), store, guild.ListAllGuildChannels, guild, 1, 2, "g", true) {
		blocked[item.ChannelID] = item.Blocked
	}
	if want := map[string]string{"cat": "NOT_EMPTY", "rules": "PROTECTED", "feed": ""}; !reflect.DeepEqual(blocked, want) {
		t.Fatalf("preview: got %v want %v", blocked, want)
	}
	resp, _, err := cleanupRetired(context.Background(), store, guild, 1, 2, "g", []string{"cat", "rules", "feed"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(guild.deleteAttempts, []string{"feed"}) || skippedByID(resp)["cat"].Reason != "NOT_EMPTY" {
		t.Fatalf("delete calls %v, skipped %+v", guild.deleteAttempts, resp.Skipped)
	}
}

// The wire shape: new fields are additive and absent when unused.
func TestP23CleanupResponseShape(t *testing.T) {
	raw, _ := json.Marshal(CleanupSkippedChannel{ChannelID: "1", Reason: "REFERENCED"})
	if string(raw) != `{"channelId":"1","reason":"REFERENCED"}` {
		t.Fatalf("an old reason keeps its old shape: %s", raw)
	}
	raw, _ = json.Marshal(CleanupSkippedChannel{ChannelID: "1", ChannelName: "rules", Reason: "PROTECTED", Protection: []string{"RULES"}})
	if string(raw) != `{"channelId":"1","channelName":"rules","reason":"PROTECTED","protection":["RULES"]}` {
		t.Fatalf("protected shape: %s", raw)
	}
}

// A channel another Champion feature is set to use (a zone alert, the trader, ...) is kept in
// preview and confirmation, and its record stays for when the feature lets go of it.
func TestP23ChannelUsedByAnotherFeatureIsKept(t *testing.T) {
	store, guild := communityFixture()
	store.inFeature = map[string]bool{"c-test": true}
	for _, item := range previewRetirables(context.Background(), store, guild.ListAllGuildChannels, guild, 1, 2, "g", true) {
		if item.ChannelID == "c-test" && item.Blocked != "REFERENCED" {
			t.Fatalf("preview: %+v", item)
		}
	}
	resp, clear, err := cleanupRetired(context.Background(), store, guild, 1, 2, "g", []string{"c-test"})
	if err != nil || len(guild.deleteAttempts) != 0 || skippedByID(resp)["c-test"].Reason != "REFERENCED" {
		t.Fatalf("got %+v, calls %v, err %v", resp, guild.deleteAttempts, err)
	}
	if len(store.forgotten) != 0 || len(clear) != 0 {
		t.Fatalf("nothing is forgotten: %v %v", store.forgotten, clear)
	}
}

// When the reference lookup fails, "in use" is unknown: nothing is deleted or forgotten.
func TestP23ReferenceLookupFailureDeletesNothing(t *testing.T) {
	store, guild := communityFixture()
	guild.protected = map[string][]string{}
	store.refErr = errors.New("database unavailable")
	for _, item := range previewRetirables(context.Background(), store, guild.ListAllGuildChannels, guild, 1, 2, "g", true) {
		if item.Blocked != "UNVERIFIED" {
			t.Fatalf("preview: %+v", item)
		}
	}
	resp, clear, err := cleanupRetired(context.Background(), store, guild, 1, 2, "g", []string{"c-test", "c-rules"})
	if err != nil || len(resp.Deleted) != 0 || len(guild.deleteAttempts) != 0 || len(resp.Skipped) != 2 {
		t.Fatalf("got %+v, calls %v, err %v", resp, guild.deleteAttempts, err)
	}
	for _, s := range resp.Skipped {
		if s.Reason != "UNVERIFIED" {
			t.Fatalf("got %+v", s)
		}
	}
	if len(store.forgotten) != 0 || len(clear) != 0 {
		t.Fatalf("nothing is forgotten: %v %v", store.forgotten, clear)
	}
}

// A channel moved into the category while the cleanup was already deleting keeps the category; a
// category whose contents cannot be read again is kept too.
func TestP23CategoryIsRecountedBeforeItsDeletion(t *testing.T) {
	for _, relistFails := range []bool{false, true} {
		store := &retiredStoreFake{rows: []repository.RetiredChannel{
			{ChannelID: "cat", Kind: "CATEGORY", Source: "ROUTE"},
			{ChannelID: "feed", Kind: "CHANNEL", Source: "ROUTE"},
		}}
		guild := &p23Guild{channels: []discord.RawGuildChannel{
			{ID: "cat", Name: "CHAMPION", Type: discordgo.ChannelTypeGuildCategory},
			{ID: "feed", Name: "old-feed", Type: discordgo.ChannelTypeGuildText, ParentID: "cat"},
		}, protected: map[string][]string{}}
		guild.beforeDelete = func(string) {
			if relistFails {
				guild.listErr = errors.New("fetch guild channels: HTTP 502")
				return
			}
			guild.channels = append(guild.channels, discord.RawGuildChannel{ID: "theirs", Name: "general", ParentID: "cat"})
		}
		resp, _, err := cleanupRetired(context.Background(), store, guild, 1, 2, "g", []string{"cat", "feed"})
		if err != nil {
			t.Fatal(err)
		}
		want := "NOT_EMPTY"
		if relistFails {
			want = "UNVERIFIED"
		}
		if !reflect.DeepEqual(guild.deleteAttempts, []string{"feed"}) || skippedByID(resp)["cat"].Reason != want {
			t.Fatalf("relistFails=%v: delete calls %v, skipped %+v", relistFails, guild.deleteAttempts, resp.Skipped)
		}
	}
}
