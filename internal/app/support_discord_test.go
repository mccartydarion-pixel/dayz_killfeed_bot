package app

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/support"
)

type fakeSupportStore struct {
	channels, expired []repository.SupportChannelJob
	posts             []repository.SupportPostJob
	set               map[int64]string
	alreadySet        bool
	posted            []int64
	released          []string
	forgotten         []string
	category          string
}

func (f *fakeSupportStore) ClaimChannel(context.Context, time.Time) (*repository.SupportChannelJob, error) {
	return popJob(&f.channels), nil
}
func (f *fakeSupportStore) ClaimExpiredChannel(context.Context, time.Time) (*repository.SupportChannelJob, error) {
	return popJob(&f.expired), nil
}
func (f *fakeSupportStore) ClaimPost(context.Context, time.Time) (*repository.SupportPostJob, error) {
	return popJob(&f.posts), nil
}
func popJob[T any](q *[]T) *T {
	if len(*q) == 0 {
		return nil
	}
	j := (*q)[0]
	*q = (*q)[1:]
	return &j
}
func (f *fakeSupportStore) ReleaseChannel(context.Context, int64, int, time.Time) error {
	f.released = append(f.released, "channel")
	return nil
}
func (f *fakeSupportStore) ReleasePost(context.Context, int64, int, time.Time) error {
	f.released = append(f.released, "post")
	return nil
}
func (f *fakeSupportStore) SetChannel(_ context.Context, id int64, channel string) (bool, error) {
	if f.alreadySet {
		return false, nil
	}
	f.set = map[int64]string{id: channel}
	return true, nil
}
func (f *fakeSupportStore) ForgetChannel(_ context.Context, _ int64, channel string) error {
	f.forgotten = append(f.forgotten, channel)
	return nil
}
func (f *fakeSupportStore) MarkPosted(_ context.Context, id int64, _ string) error {
	f.posted = append(f.posted, id)
	return nil
}
func (f *fakeSupportStore) SupportCategory(context.Context, int64) (string, error) {
	return f.category, nil
}
func (f *fakeSupportStore) SaveSupportCategory(_ context.Context, _ int64, id string) error {
	f.category = id
	return nil
}

func (f *fakeSupportStore) WithGuildLock(_ context.Context, _ int64, fn func() error) error {
	return fn()
}

// The panel is tested against the real store (support_panel_integration_test.go).
func (f *fakeSupportStore) ClaimPanel(context.Context, time.Time) (*repository.SupportPanelJob, error) {
	return nil, nil
}
func (f *fakeSupportStore) Panel(context.Context, int64) (repository.SupportPanel, error) {
	return repository.SupportPanel{}, nil
}
func (f *fakeSupportStore) SavePanel(context.Context, int64, repository.SupportPanel) error {
	return nil
}
func (f *fakeSupportStore) EndPanel(context.Context, repository.SupportPanelJob, bool, time.Time) error {
	return nil
}

type fakeSupportDiscord struct {
	*fakeDeskDiscord
	deleted   []string
	deleteErr error
}

func (f *fakeSupportDiscord) ChannelDelete(id string) error {
	f.deleted = append(f.deleted, id)
	return f.deleteErr
}

func (f *fakeSupportDiscord) ChannelMessage(string, string) (*discordgo.Message, error) {
	return nil, errors.New("not used")
}
func (f *fakeSupportDiscord) ChannelMessages(string, int) ([]*discordgo.Message, error) {
	return nil, errors.New("not used")
}
func (f *fakeSupportDiscord) ChannelMessageEditComplex(*discordgo.MessageEdit) (*discordgo.Message, error) {
	return nil, errors.New("not used")
}

const testSupportPlayer = "100000000000000001"

func supportFixture() (*fakeSupportStore, *fakeDeskStore, *fakeSupportDiscord, *supportDesk) {
	store, roles, api := &fakeSupportStore{}, newFakeDeskStore(), &fakeSupportDiscord{fakeDeskDiscord: &fakeDeskDiscord{}}
	return store, roles, api, newSupportDesk(store, roles, api, "https://example.test", &sync.Mutex{})
}

func supportTestTicket() repository.SupportTicket {
	subject, category, channel := "Door @everyone", "BUG", "c-1"
	return repository.SupportTicket{ID: 9, Kind: repository.TicketKindGeneral, Status: repository.SupportWaitingStaff, PlayerID: 3, PlayerName: "Asker", Subject: &subject,
		Category: &category, OpeningMessage: "help @everyone", OpenedByDiscordID: testSupportPlayer, DiscordChannelID: &channel}
}

func TestSupportDeskCreatesOnePrivateReadOnlyChannel(t *testing.T) {
	store, roles, api, desk := supportFixture()
	store.channels = []repository.SupportChannelJob{{Ticket: supportTestTicket(), DiscordGuildID: "guild", GuildRowID: 1}}
	desk.pass(context.Background())
	if store.set[9] != "ch-support-9" || store.category != "ch-"+discord.SupportCategoryName || roles.setup.StaffRoleID == "" || roles.setup.CategoryID != "" {
		t.Fatalf("set=%v category=%q setup=%+v", store.set, store.category, roles.setup)
	}
	channel := api.channelsCreated[1]
	if channel.ParentID != store.category {
		t.Fatalf("parent %q", channel.ParentID)
	}
	seen := map[string]bool{}
	for _, o := range channel.PermissionOverwrites {
		seen[o.ID] = true
		canType := o.Allow&discordgo.PermissionSendMessages != 0
		switch o.ID {
		case "bot":
			if !canType {
				t.Error("the bot cannot post")
			}
		case "guild":
			if o.Deny&discordgo.PermissionViewChannel == 0 || o.Allow != 0 {
				t.Errorf("everyone: %+v", o)
			}
		default:
			if canType || o.Deny&discordgo.PermissionSendMessages == 0 || o.Allow&discordgo.PermissionViewChannel == 0 {
				t.Errorf("%s: %+v", o.ID, o)
			}
		}
	}
	for _, id := range []string{"bot", "guild", testSupportPlayer, roles.setup.StaffRoleID, roles.setup.OwnerRoleID} {
		if !seen[id] {
			t.Errorf("no access rule for %s", id)
		}
	}
	if len(seen) != 5 {
		t.Errorf("unexpected access rules: %v", seen)
	}
	opening := api.sent["ch-support-9"][0]
	if len(opening.AllowedMentions.Parse) != 0 || !slices.Equal(opening.AllowedMentions.Users, []string{testSupportPlayer}) || len(opening.AllowedMentions.Roles) != 1 ||
		strings.Contains(opening.Content, "everyone") || len(opening.Components) != 1 {
		t.Fatalf("opening %+v %+v", opening, opening.AllowedMentions)
	}
}

func TestSupportDeskChannelFailuresLeaveNoStray(t *testing.T) {
	job := []repository.SupportChannelJob{{Ticket: supportTestTicket(), DiscordGuildID: "guild"}}
	t.Run("missing permission", func(t *testing.T) {
		store, _, api, desk := supportFixture()
		store.channels, api.roleErr = job, errors.New("missing permissions")
		desk.pass(context.Background())
		if len(store.set) != 0 || !slices.Equal(store.released, []string{"channel"}) {
			t.Fatalf("set=%v released=%v", store.set, store.released)
		}
	})
	t.Run("opening message refused", func(t *testing.T) {
		store, _, api, desk := supportFixture()
		store.channels, api.sendErr = job, errors.New("outage")
		desk.pass(context.Background())
		if !slices.Equal(api.deleted, []string{"ch-support-9"}) || len(store.set) != 0 || !slices.Equal(store.released, []string{"channel"}) {
			t.Fatalf("deleted=%v set=%v released=%v", api.deleted, store.set, store.released)
		}
	})
	t.Run("another instance was first", func(t *testing.T) {
		store, _, api, desk := supportFixture()
		store.channels, store.alreadySet = job, true
		desk.pass(context.Background())
		if !slices.Equal(api.deleted, []string{"ch-support-9"}) {
			t.Fatalf("deleted=%v", api.deleted)
		}
	})
	t.Run("full category", func(t *testing.T) {
		store, _, api, desk := supportFixture()
		store.channels, store.category = job, "cat"
		api.channels = []*discordgo.Channel{{ID: "cat", Type: discordgo.ChannelTypeGuildCategory}}
		for i := 0; i < 50; i++ {
			api.channels = append(api.channels, &discordgo.Channel{ParentID: "cat"})
		}
		desk.pass(context.Background())
		if len(api.channelsCreated) != 0 || !slices.Equal(store.released, []string{"channel"}) {
			t.Fatalf("created=%v released=%v", api.channelsCreated, store.released)
		}
	})
}

func TestSupportDeskPostsAndPingsTheOtherSide(t *testing.T) {
	store, roles, api, desk := supportFixture()
	roles.setup = repository.ShopTicketDiscordSetup{StaffRoleID: "300000000000000003"}
	post := func(id int64, role string) repository.SupportPostJob {
		return repository.SupportPostJob{Ticket: supportTestTicket(), Message: repository.SupportMessage{ID: id, AuthorRole: role, AuthorDiscordID: "200000000000000002", Body: "@everyone hi"}}
	}
	store.posts = []repository.SupportPostJob{post(1, repository.SupportAuthorPlayer), post(2, repository.SupportAuthorStaff), post(3, repository.SupportAuthorSystem)}
	desk.pass(context.Background())
	sent := api.sent["c-1"]
	if !slices.Equal(store.posted, []int64{1, 2, 3}) || len(sent) != 3 {
		t.Fatalf("posted=%v sent=%d", store.posted, len(sent))
	}
	for i, want := range []string{"<@&300000000000000003>", "<@" + testSupportPlayer + ">", ""} {
		if sent[i].Content != want || len(sent[i].AllowedMentions.Parse) != 0 {
			t.Errorf("message %d: content %q mentions %+v", i+1, sent[i].Content, sent[i].AllowedMentions)
		}
	}
	if len(sent[2].Components) != 0 {
		t.Error("the closing notice still has buttons")
	}

	// An outage keeps the reply for later; a deleted channel is forgotten so a new one is made.
	store.posted, store.posts, api.sendErr = nil, []repository.SupportPostJob{post(4, "STAFF")}, errors.New("outage")
	desk.pass(context.Background())
	if len(store.posted) != 0 || !slices.Equal(store.released, []string{"post"}) || len(store.forgotten) != 0 {
		t.Fatalf("outage: posted=%v released=%v forgotten=%v", store.posted, store.released, store.forgotten)
	}
	store.posts, api.sendErr = []repository.SupportPostJob{post(4, "STAFF")}, deskRESTError(404, discordgo.ErrCodeUnknownChannel)
	desk.pass(context.Background())
	if !slices.Equal(store.forgotten, []string{"c-1"}) {
		t.Fatalf("deleted channel: forgotten=%v", store.forgotten)
	}
}

func TestSupportDeskRemovesExpiredChannels(t *testing.T) {
	for name, c := range map[string]struct {
		err    error
		forget bool
	}{
		"removed":      {nil, true},
		"already gone": {deskRESTError(404, discordgo.ErrCodeUnknownChannel), true},
		"outage":       {errors.New("outage"), false},
	} {
		store, _, api, desk := supportFixture()
		store.expired, api.deleteErr = []repository.SupportChannelJob{{Ticket: supportTestTicket()}}, c.err
		desk.pass(context.Background())
		if !slices.Equal(api.deleted, []string{"c-1"}) || (len(store.forgotten) == 1) != c.forget {
			t.Errorf("%s: deleted=%v forgotten=%v", name, api.deleted, store.forgotten)
		}
	}
	var none *supportDesk
	none.wake() // the API calls this before Discord is connected
}

func TestSupportPresser(t *testing.T) {
	setup := repository.ShopTicketDiscordSetup{OwnerRoleID: "o", StaffRoleID: "s"}
	ticket := func(linked bool) repository.SupportDiscordTicket {
		return repository.SupportDiscordTicket{Ticket: supportTestTicket(), OpenerLinked: linked}
	}
	for name, c := range map[string]struct {
		linked bool
		user   string
		roles  []string
		setup  repository.ShopTicketDiscordSetup
		ok     bool
		player bool
	}{
		"the player":                {true, testSupportPlayer, nil, setup, true, true},
		"the player, link removed":  {false, testSupportPlayer, []string{"s"}, setup, false, true},
		"staff role":                {true, "2", []string{"x", "s"}, setup, true, false},
		"owner role":                {true, "2", []string{"o"}, setup, true, false},
		"server owner":              {true, "guild-owner", nil, setup, true, false},
		"somebody else":             {true, "2", []string{"x"}, setup, false, false},
		"no roles set up, no match": {true, "2", []string{""}, repository.ShopTicketDiscordSetup{}, false, false},
	} {
		actor, ok := supportPresser(ticket(c.linked), c.setup, c.user, c.roles, "guild-owner")
		if ok != c.ok || (actor.Player != nil) != c.player || actor.DiscordID != c.user || actor.Via != support.ViaDiscord {
			t.Errorf("%s: ok=%v actor=%+v", name, ok, actor)
		}
	}
}

func TestSupportCustomIDs(t *testing.T) {
	form := discord.BuildSupportReplyModal(12, 1500)
	if action, id, ok := discord.ParseSupportCustomID(form.CustomID); !ok || action != discord.SupportActionReplyModal || id != 12 {
		t.Fatal(action, id, ok)
	}
	// The form's id must not match the Reply button's route, which is answered with a form.
	if strings.HasPrefix(form.CustomID, discord.SupportReplyPrefix) {
		t.Fatal("the form id has the button's prefix")
	}
	for _, bad := range []string{"", "champion:support:", "champion:support:reply", "champion:support:reply:0", "champion:support:reply:x", "champion:support:drop:1", "champion:shoporder:issue:1"} {
		if _, _, ok := discord.ParseSupportCustomID(bad); ok {
			t.Errorf("%q was accepted", bad)
		}
	}
}
