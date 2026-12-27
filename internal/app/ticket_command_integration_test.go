//go:build integration

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// ticketDiscord answers every Discord request and keeps the interaction answers.
type ticketDiscord struct {
	mu      sync.Mutex
	answers []map[string]any
}

func (d *ticketDiscord) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/callback") {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, err
		}
		d.mu.Lock()
		d.answers = append(d.answers, body)
		d.mu.Unlock()
	}
	return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
}

type ticketPress struct {
	w       *factionWorld
	discord *ticketDiscord
	session *discordgo.Session
	guild   string
	n       int
}

// do runs one interaction and returns the answer: its Discord type and its data as JSON.
func (p *ticketPress) do(user, id string, kind discordgo.InteractionType, data discordgo.InteractionData) (int, string) {
	p.w.t.Helper()
	p.n++
	if id == "" {
		id = fmt.Sprintf("%d%d", time.Now().UnixNano(), p.n)
	}
	before := len(p.discord.answers)
	p.w.a.HandleTicketInteraction(p.session, &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID: id, AppID: "app", Token: fmt.Sprintf("tok-%s-%d", id, p.n), Type: kind, GuildID: p.guild, Data: data,
		Member: &discordgo.Member{User: &discordgo.User{ID: user}},
	}})
	if len(p.discord.answers) != before+1 {
		p.w.t.Fatalf("%d answers to one interaction", len(p.discord.answers)-before)
	}
	answer := p.discord.answers[before]
	body, _ := answer["data"].(map[string]any)
	if kind != discordgo.InteractionMessageComponent && body["flags"] != float64(discordgo.MessageFlagsEphemeral) {
		p.w.t.Fatalf("the answer is not private: %v", answer)
	}
	raw, _ := json.Marshal(body)
	return int(answer["type"].(float64)), string(raw)
}

func (p *ticketPress) command(user string) string {
	p.w.t.Helper()
	_, body := p.do(user, "", discordgo.InteractionApplicationCommand, discordgo.ApplicationCommandInteractionData{Name: "ticket"})
	return body
}

func (p *ticketPress) choose(user string, installation int64) string {
	p.w.t.Helper()
	kind, body := p.do(user, "", discordgo.InteractionMessageComponent, discordgo.MessageComponentInteractionData{
		CustomID: discord.TicketServerMenuID, ComponentType: discordgo.SelectMenuComponent, Values: []string{fmt.Sprint(installation)}})
	if kind != int(discordgo.InteractionResponseUpdateMessage) {
		p.w.t.Fatalf("choosing a server answered with type %d", kind)
	}
	return body
}

func (p *ticketPress) submit(user, id string, installation int64, subject string) string {
	p.w.t.Helper()
	input := func(id, value string) discordgo.MessageComponent {
		return &discordgo.ActionsRow{Components: []discordgo.MessageComponent{&discordgo.TextInput{CustomID: id, Value: value}}}
	}
	_, body := p.do(user, id, discordgo.InteractionModalSubmit, discordgo.ModalSubmitInteractionData{
		CustomID:   fmt.Sprintf("%s%d:BUG", discord.TicketFormPrefix, installation),
		Components: []discordgo.MessageComponent{input("subject", subject), input("message", "It will not open @everyone")}})
	return body
}

func (p *ticketPress) tickets() (n int) {
	p.w.t.Helper()
	if err := p.w.a.DB.Pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM shop_order_tickets WHERE kind='GENERAL' AND organization_id = ANY($1)`,
		[]int64{p.w.a1.OrgID, p.w.b1.OrgID}).Scan(&n); err != nil {
		p.w.t.Fatal(err)
	}
	return n
}

// secondServer adds another installation with its own game server to f's Discord server.
func (w *factionWorld) secondServer(f installationFixture) installationFixture {
	w.t.Helper()
	if err := w.a.DB.Pool.QueryRow(context.Background(), `INSERT INTO installations(organization_id, discord_guild_connection_id, status) VALUES($1,$2,'ACTIVE') RETURNING id`,
		f.OrgID, f.ConnectionID).Scan(&f.InstallationID); err != nil {
		w.t.Fatal(err)
	}
	w.attachServer(f)
	return f
}

func TestTicketCommand(t *testing.T) {
	w := newFactionWorld(t)
	w.a.supportRepo = repository.NewSupportTicketRepository(w.a.DB.Pool)
	session, err := discordgo.New("Bot test")
	if err != nil {
		t.Fatal(err)
	}
	fake := &ticketDiscord{}
	session.Client = &http.Client{Transport: fake}
	press := &ticketPress{w: w, discord: fake, session: session, guild: w.a1.DiscordGuildID}
	first, second, third := w.a1, w.secondServer(w.a1), w.secondServer(w.a1)
	for f, name := range map[installationFixture]string{first: "Alpha", second: "Bravo", third: "Charlie"} {
		_, server := w.gameContext(f)
		if _, err := w.a.DB.Pool.Exec(context.Background(), `UPDATE game_servers SET display_name=$2 WHERE id=$1`, server, name); err != nil {
			t.Fatal(err)
		}
	}
	me, unlinked, unseen, foreign := w.players[0], w.players[1], w.players[2], w.players[3]
	player := w.linkPlayer(first, me, "Asker")
	w.insertKill(first, player, time.Now(), false)
	w.insertKill(second, player, time.Now(), false)
	w.linkPlayer(first, unseen, "Newcomer")
	w.supportPlayer(w.b1, foreign, "Foreigner")
	has := func(what, body string, want ...string) {
		t.Helper()
		for _, s := range want {
			if !strings.Contains(body, s) {
				t.Fatalf("%s: %q is missing from %s", what, s, body)
			}
		}
	}
	hasNot := func(what, body string, not ...string) {
		t.Helper()
		for _, s := range not {
			if strings.Contains(body, s) {
				t.Fatalf("%s: %q must not be in %s", what, s, body)
			}
		}
	}

	// Off everywhere: the command says so and an old form opens nothing.
	has("off", press.command(me), ticketTextOff)
	has("off, unlinked", press.command(unlinked), ticketTextOff)
	has("off, form", press.submit(me, "", first.InstallationID, "Door stuck"), ticketTextOff)

	// One of the servers takes tickets: no question about the server.
	w.supportSwitch(first, true)
	has("one server", press.command(me), "Alpha", fmt.Sprintf("%s%d:BUG", discord.TicketTopicPrefix, first.InstallationID), "Issue with order")
	// The button of the public support channel is the same start, answered privately.
	kind, viaButton := press.do(me, "", discordgo.InteractionMessageComponent, discordgo.MessageComponentInteractionData{CustomID: discord.TicketOpenButtonID, ComponentType: discordgo.ButtonComponent})
	if kind != int(discordgo.InteractionResponseChannelMessageWithSource) || viaButton != press.command(me) || !strings.Contains(viaButton, `"flags":64`) {
		t.Fatalf("Open support answered with type %d: %s", kind, viaButton)
	}
	for _, r := range w.ticketRoutes() {
		if r.Match == discord.TicketOpenButtonID && r.Ack != discord.AckPrivate {
			t.Fatal("Open support would edit the public message")
		}
	}
	has("unlinked", press.command(unlinked), "/link")
	has("linked, never seen", press.command(unseen), ticketTextNotSeen)
	has("linked on another Discord server", press.command(foreign), "/link")
	has("form for a server that is off", press.submit(me, "", second.InstallationID, "Door stuck"), ticketTextNotThis)

	// Two of three: the player chooses, and never sees the one they have not played on.
	w.supportSwitch(second, true)
	w.supportSwitch(third, true)
	w.supportSwitch(w.b1, true)
	menu := press.command(me)
	has("menu", menu, "Alpha", "Bravo", discord.TicketServerMenuID)
	hasNot("menu", menu, "Charlie", discord.TicketTopicPrefix)
	has("chosen", press.choose(me, second.InstallationID), "Bravo", fmt.Sprintf("%s%d:OTHER", discord.TicketTopicPrefix, second.InstallationID))
	for what, id := range map[string]int64{"not played on": third.InstallationID, "another Discord server": w.b1.InstallationID, "nonsense": 0} {
		has("choosing "+what, press.choose(me, id), ticketTextNotThis)
		if id > 0 {
			has("form for "+what, press.submit(me, "", id, "Door stuck"), ticketTextNotThis)
		}
	}
	has("another server's player", press.submit(foreign, "", first.InstallationID, "Door stuck"), "/link")
	kind, form := press.do(me, "", discordgo.InteractionMessageComponent, discordgo.MessageComponentInteractionData{
		CustomID: fmt.Sprintf("%s%d:BUG", discord.TicketTopicPrefix, second.InstallationID), ComponentType: discordgo.ButtonComponent})
	if kind != int(discordgo.InteractionResponseModal) {
		t.Fatalf("a topic answered with type %d", kind)
	}
	has("form", form, fmt.Sprintf("%s%d:BUG", discord.TicketFormPrefix, second.InstallationID), `"max_length":1000`, `"min_length":4`)
	has("short subject", press.submit(me, "", second.InstallationID, " x "), "Nothing was opened")
	if n := press.tickets(); n != 0 {
		t.Fatalf("%d tickets before the first valid form", n)
	}

	// A valid form opens one ticket, on the chosen server; the same submit again is the same ticket.
	opened := press.submit(me, "900000000000000001", second.InstallationID, "Door stuck")
	// One process answers an interaction once; this is the same submit reaching another instance.
	again, err := w.a.openTicketFromDiscord(context.Background(), w.a1.DiscordGuildID, me, "900000000000000001", second.InstallationID, "BUG", "Door stuck", "It will not open")
	if n := press.tickets(); err != nil || n != 1 {
		t.Fatalf("%d tickets after a repeated submit (err %v)", n, err)
	}
	mine := w.getJSON(supportMinePath(second, ""), me)["items"].([]any)
	if len(mine) != 1 {
		t.Fatalf("on the website: %v", mine)
	}
	ticket := mine[0].(map[string]any)
	has("opened", opened, fmt.Sprintf("Ticket #%d is open", idOf(ticket)))
	if again.ID != idOf(ticket) {
		t.Fatalf("the repeated submit returned ticket %d, want %d", again.ID, idOf(ticket))
	}
	var via, by string
	if err := w.a.DB.Pool.QueryRow(context.Background(), `SELECT opened_via, opened_by_discord_id FROM shop_order_tickets WHERE id=$1`, idOf(ticket)).Scan(&via, &by); err != nil {
		t.Fatal(err)
	}
	if ticket["subject"] != "Door stuck" || ticket["category"] != "BUG" || ticket["status"] != "WAITING_STAFF" || via != "DISCORD" || by != me {
		t.Fatalf("ticket %v via %s by %s", ticket, via, by)
	}
	if len(w.getJSON(supportMinePath(first, ""), me)["items"].([]any)) != 0 {
		t.Fatal("the ticket is on the wrong server")
	}

	// The limits are the website's, counted together with it.
	w.expect(w.do(http.MethodPost, supportMinePath(second, ""), me, map[string]any{"category": "BUG", "subject": "From the site", "message": "m", "clientKey": "web-000001"}), 201, "second ticket, on the site")
	has("third open ticket", press.submit(me, "", second.InstallationID, "Door stuck"), "already have 2 open tickets")
	for _, item := range w.getJSON(supportMinePath(second, ""), me)["items"].([]any) {
		w.expect(w.do(http.MethodPost, supportMinePath(second, fmt.Sprintf("/%d/close", idOf(item.(map[string]any)))), me, nil), 200, "close")
	}
	has("third today", press.submit(me, "", second.InstallationID, "Door stuck"), "is open")
	has("fourth today", press.submit(me, "", second.InstallationID, "Door stuck"), "3 tickets in 24 hours")
	if _, err := w.a.DB.Pool.Exec(context.Background(), `UPDATE installations SET status='SUSPENDED' WHERE id=$1`, first.InstallationID); err != nil {
		t.Fatal(err)
	}
	has("suspended", press.submit(me, "", first.InstallationID, "Door stuck"), "paused")
	if n := press.tickets(); n != 3 {
		t.Fatalf("%d tickets at the end, want 3", n)
	}
}

func (w *factionWorld) ticketRoutes() []discord.RouteInfo {
	routes := &discord.InteractionRouter{}
	w.a.routeTicketCommand(routes)
	return routes.Routes()
}
