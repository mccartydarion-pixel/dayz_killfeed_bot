//go:build integration

package repository

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

type supportWorld struct {
	*confirmationWorld
	repo *SupportTicketRepository
	n    int
}

func newSupportWorld(t *testing.T) *supportWorld {
	w := &supportWorld{confirmationWorld: newConfirmationWorld(t), repo: NewSupportTicketRepository(nil)}
	w.repo = NewSupportTicketRepository(w.db.Pool)
	// Claims are global: nothing another test left behind may be picked up here.
	_, err := w.db.Pool.Exec(w.ctx, `DELETE FROM shop_order_tickets WHERE kind='GENERAL'`)
	must(t, err)
	return w
}

func (w *supportWorld) scope() SupportScope { return SupportScope{w.a.OrgID, w.a.InstallationID} }
func (w *supportWorld) me() SupportPlayer   { return SupportPlayer{w.playerA, "100000000000000001"} }

func (w *supportWorld) key() string {
	w.n++
	return fmt.Sprintf("key-%06d", w.n)
}

func (w *supportWorld) newTicket(key string) (SupportTicket, bool, error) {
	return w.repo.Open(w.ctx, NewSupportTicket{Scope: w.scope(), Player: w.me(), Category: "BUG", Subject: "Door stuck", Message: "It will not open", Via: "SITE", ClientKey: key})
}

func (w *supportWorld) opened() SupportTicket {
	w.t.Helper()
	t, created, err := w.newTicket(w.key())
	must(w.t, err)
	if !created {
		w.t.Fatal("not created")
	}
	return t
}

func (w *supportWorld) say(ticket int64, player bool, text string) (SupportTicket, SupportMessage, error) {
	in := SupportReply{Scope: w.scope(), TicketID: ticket, AuthorDiscordID: "900000000000000009", Via: "DISCORD", Body: text, ClientKey: w.key()}
	if player {
		me := w.me()
		in.Player, in.AuthorDiscordID, in.Via = &me, me.DiscordID, "SITE"
	}
	t, m, _, err := w.repo.Reply(w.ctx, in)
	return t, m, err
}

func (w *supportWorld) age(ticket int64, by string) {
	w.t.Helper()
	_, err := w.db.Pool.Exec(w.ctx, `UPDATE shop_order_tickets SET opened_at=opened_at - $2::interval WHERE id=$1`, ticket, by)
	must(w.t, err)
	_, err = w.db.Pool.Exec(w.ctx, `UPDATE support_ticket_messages SET created_at=created_at - $2::interval WHERE ticket_id=$1`, ticket, by)
	must(w.t, err)
}

func TestSupportConversationAndClose(t *testing.T) {
	w := newSupportWorld(t)
	me := w.me()
	tk := w.opened()
	if tk.Status != SupportWaitingStaff || tk.Kind != TicketKindGeneral || tk.PurchaseID != nil || tk.PlayerName != "Canary A" {
		t.Fatalf("opened %+v", tk)
	}
	tk, _, err := w.say(tk.ID, false, "Which door?")
	must(t, err)
	if tk.Status != SupportWaitingPlayer || tk.LastStaffMessageAt == nil {
		t.Fatalf("after staff: %+v", tk)
	}
	tk, _, err = w.say(tk.ID, true, "The red one")
	must(t, err)
	if tk.Status != SupportWaitingStaff {
		t.Fatalf("after player: %+v", tk)
	}
	tk, err = w.repo.Close(w.ctx, w.scope(), nil, tk.ID, "900000000000000009", "DISCORD")
	must(t, err)
	if tk.Status != SupportClosed || tk.ClosedAt == nil {
		t.Fatalf("closed: %+v", tk)
	}
	_, _, err = w.say(tk.ID, true, "Wait")
	wantIs(t, "a reply after closing", err, ErrSupportTicketClosed)
	_, err = w.repo.Close(w.ctx, w.scope(), &me, tk.ID, me.DiscordID, "SITE")
	wantIs(t, "a second close", err, ErrSupportTicketClosed)
	all, err := w.repo.Messages(w.ctx, w.scope(), tk.ID, 0, 50)
	must(t, err)
	if len(all) != 3 || all[0].Body != "Which door?" || all[0].AuthorRole != SupportAuthorStaff || all[1].AuthorRole != SupportAuthorPlayer || all[2].AuthorRole != SupportAuthorSystem {
		t.Fatalf("messages %+v", all)
	}
	rest, err := w.repo.Messages(w.ctx, w.scope(), tk.ID, all[0].ID, 1)
	must(t, err)
	if len(rest) != 1 || rest[0].ID != all[1].ID {
		t.Fatalf("page %+v", rest)
	}
}

// Another player, another account on the same player, another installation and another organization
// all get "not found" on every call.
func TestSupportTicketsAreScoped(t *testing.T) {
	w := newSupportWorld(t)
	tk := w.opened()
	other := SupportScope{w.b.OrgID, w.b.InstallationID}
	for name, c := range map[string]struct {
		s SupportScope
		p *SupportPlayer
	}{
		"another player":            {w.scope(), &SupportPlayer{w.playerB, w.me().DiscordID}},
		"a re-linked account":       {w.scope(), &SupportPlayer{w.playerA, "100000000000000002"}},
		"another tenant, as player": {other, &SupportPlayer{w.playerA, w.me().DiscordID}},
		"another tenant, as staff":  {other, nil},
		"another organization":      {SupportScope{w.b.OrgID, w.a.InstallationID}, nil},
		"another installation":      {SupportScope{w.a.OrgID, w.b.InstallationID}, nil},
	} {
		if _, err := w.repo.Get(w.ctx, c.s, c.p, tk.ID); !errors.Is(err, ErrSupportTicketNotFound) {
			t.Errorf("%s read: %v", name, err)
		}
		if _, _, _, err := w.repo.Reply(w.ctx, SupportReply{Scope: c.s, Player: c.p, TicketID: tk.ID, AuthorDiscordID: "1", Via: "SITE", Body: "x", ClientKey: w.key()}); !errors.Is(err, ErrSupportTicketNotFound) {
			t.Errorf("%s reply: %v", name, err)
		}
		if _, err := w.repo.Close(w.ctx, c.s, c.p, tk.ID, "1", "SITE"); !errors.Is(err, ErrSupportTicketNotFound) {
			t.Errorf("%s close: %v", name, err)
		}
		var list []SupportTicket
		var err error
		if c.p != nil {
			list, err = w.repo.ListForPlayer(w.ctx, c.s, *c.p, 0, 50)
		} else {
			list, err = w.repo.ListForStaff(w.ctx, c.s, "", 0, 50)
		}
		if err != nil || len(list) != 0 {
			t.Errorf("%s list: %d tickets, %v", name, len(list), err)
		}
	}
	if m, err := w.repo.Messages(w.ctx, other, tk.ID, 0, 50); err != nil || len(m) != 0 {
		t.Errorf("another tenant's messages: %v %v", m, err)
	}
	if got, err := w.repo.Get(w.ctx, w.scope(), nil, tk.ID); err != nil || got.Status != SupportWaitingStaff {
		t.Fatalf("ticket after refused calls: %+v %v", got, err)
	}
}

func TestSupportAndOrderTicketsStayApart(t *testing.T) {
	w := newSupportWorld(t)
	o := w.delivered()
	_, orderTicket, err := w.issue(o, "nothing there")
	must(t, err)
	_, err = w.db.Pool.Exec(w.ctx, `UPDATE shop_order_tickets SET opened_by_discord_id=$2 WHERE id=$1`, orderTicket.ID, w.me().DiscordID)
	must(t, err)
	general := w.opened()

	// The Shop's functions see order tickets only.
	list, err := w.conf.ListTickets(w.ctx, w.a.OrgID, w.a.InstallationID, "", 0, 50)
	must(t, err)
	if len(list) != 1 || list[0].ID != orderTicket.ID {
		t.Fatalf("order list %+v", list)
	}
	_, err = w.conf.GetTicket(w.ctx, w.a.OrgID, w.a.InstallationID, general.ID, 0)
	wantIs(t, "order read of a general ticket", err, ErrShopTicketNotFound)
	_, err = w.conf.ResolveTicket(w.ctx, w.a.OrgID, w.a.InstallationID, general.ID, 0, TicketResolutionCompleted, "")
	wantIs(t, "order resolve of a general ticket", err, ErrShopTicketNotFound)
	_, err = w.conf.SetTicketChannel(w.ctx, w.a.OrgID, w.a.InstallationID, general.ID, "1")
	wantIs(t, "order channel of a general ticket", err, ErrShopTicketNotFound)
	jobs, err := w.conf.ClaimTicketsNeedingChannel(w.ctx, time.Now(), general.ID, 10)
	if err != nil || len(jobs) != 0 {
		t.Fatalf("order channel claim: %+v %v", jobs, err)
	}

	// The player sees both; the order ticket is read-only; staff support lists general only.
	mine, err := w.repo.ListForPlayer(w.ctx, w.scope(), w.me(), 0, 50)
	must(t, err)
	if len(mine) != 2 || mine[0].ID != general.ID || mine[1].Kind != TicketKindOrder || *mine[1].PurchaseID != o.purchase {
		t.Fatalf("player list %+v", mine)
	}
	_, _, err = w.say(orderTicket.ID, true, "hello")
	wantIs(t, "a reply on an order ticket", err, ErrSupportOrderTicket)
	me := w.me()
	_, err = w.repo.Close(w.ctx, w.scope(), &me, orderTicket.ID, me.DiscordID, "SITE")
	wantIs(t, "closing an order ticket", err, ErrSupportOrderTicket)
	_, _, err = w.say(orderTicket.ID, false, "hello")
	wantIs(t, "a staff reply on an order ticket", err, ErrSupportTicketNotFound)
	staff, err := w.repo.ListForStaff(w.ctx, w.scope(), "", 0, 50)
	if err != nil || len(staff) != 1 || staff[0].ID != general.ID {
		t.Fatalf("staff list %+v %v", staff, err)
	}
}

func TestSupportLimits(t *testing.T) {
	w := newSupportWorld(t)
	key := w.key()
	first, _, err := w.newTicket(key)
	must(t, err)
	if again, created, err := w.newTicket(key); err != nil || created || again.ID != first.ID {
		t.Fatalf("a double click: %+v %v %v", again, created, err)
	}
	second := w.opened()
	_, _, err = w.newTicket(w.key())
	wantIs(t, "a third open ticket", err, ErrSupportTooManyOpen)
	for _, id := range []int64{first.ID, second.ID} {
		_, err = w.repo.Close(w.ctx, w.scope(), nil, id, "9", "SITE")
		must(t, err)
	}
	third := w.opened()
	_, _, err = w.newTicket(w.key())
	wantIs(t, "a fourth ticket in a day", err, ErrSupportTooManyNew)
	w.age(first.ID, "25 hours")
	w.opened()

	for i := 0; i < SupportMaxPlayerPerMinute; i++ {
		_, _, err = w.say(third.ID, true, "more")
		must(t, err)
	}
	_, _, err = w.say(third.ID, true, "more")
	wantIs(t, "a sixth message in a minute", err, ErrSupportTooFast)
	_, _, err = w.say(third.ID, false, "staff are not limited")
	must(t, err)
	fill := func(n int, role string) {
		_, err := w.db.Pool.Exec(w.ctx, `INSERT INTO support_ticket_messages(ticket_id, organization_id, installation_id, author_role, author_discord_id, via, body, created_at)
SELECT $1,$2,$3,$4,$5,'SITE','x',NOW() - INTERVAL '2 hours' FROM generate_series(1,$6::int)`, third.ID, w.a.OrgID, w.a.InstallationID, role, w.me().DiscordID, n)
		must(t, err)
	}
	w.age(third.ID, "2 hours")
	fill(SupportMaxPlayerPerDay-SupportMaxPlayerPerMinute, SupportAuthorPlayer)
	_, _, err = w.say(third.ID, true, "more")
	wantIs(t, "a 61st message in a day", err, ErrSupportTooFast)
	w.age(third.ID, "25 hours")
	fill(SupportMaxMessagesPerTicket-SupportMaxPlayerPerDay-1, SupportAuthorStaff)
	_, _, err = w.say(third.ID, true, "more")
	wantIs(t, "a message past the ticket's limit", err, ErrSupportTicketFull)

	_, err = w.db.Pool.Exec(w.ctx, `UPDATE installations SET status='SUSPENDED' WHERE id=$1`, w.a.InstallationID)
	must(t, err)
	_, _, err = w.newTicket(w.key())
	wantIs(t, "opening while suspended", err, ErrSupportSuspended)
	_, _, err = w.say(third.ID, false, "x")
	wantIs(t, "answering while suspended", err, ErrSupportSuspended)
}

func TestSupportConcurrentRequests(t *testing.T) {
	w := newSupportWorld(t)
	run := func(n int, f func(int) error) (ok int) {
		var wg sync.WaitGroup
		var mu sync.Mutex
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if f(i) == nil {
					mu.Lock()
					ok++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		return
	}
	if ok := run(8, func(i int) error { _, _, err := w.newTicket(fmt.Sprintf("race-%06d", i)); return err }); ok != SupportMaxOpenPerPlayer {
		t.Fatalf("%d of 8 concurrent tickets opened", ok)
	}
	mine, err := w.repo.ListForPlayer(w.ctx, w.scope(), w.me(), 0, 50)
	must(t, err)
	id, me := mine[0].ID, w.me()
	if ok := run(6, func(int) error {
		_, _, _, err := w.repo.Reply(w.ctx, SupportReply{Scope: w.scope(), Player: &me, TicketID: id, AuthorDiscordID: me.DiscordID, Via: "SITE", Body: "once", ClientKey: "same-key-1"})
		return err
	}); ok != 6 {
		t.Fatalf("%d of 6 repeats answered", ok)
	}
	if m, _ := w.repo.Messages(w.ctx, w.scope(), id, 0, 50); len(m) != 1 {
		t.Fatalf("a repeated submit stored %d messages", len(m))
	}
	if ok := run(5, func(int) error { _, err := w.repo.Close(w.ctx, w.scope(), nil, id, "9", "SITE"); return err }); ok != 1 {
		t.Fatalf("%d of 5 concurrent closes won", ok)
	}
}

func TestSupportDiscordQueue(t *testing.T) {
	w := newSupportWorld(t)
	now := time.Now().Add(time.Second)
	tk := w.opened()
	_, m1, err := w.say(tk.ID, true, "one")
	must(t, err)
	_, m2, err := w.say(tk.ID, false, "two")
	must(t, err)

	// Nothing is posted before the channel exists; a claimed channel is not claimed twice.
	if p, err := w.repo.ClaimPost(w.ctx, now); err != nil || p != nil {
		t.Fatalf("post without a channel: %+v %v", p, err)
	}
	job, err := w.repo.ClaimChannel(w.ctx, now)
	must(t, err)
	if job == nil || job.Ticket.ID != tk.ID || job.Attempts != 1 || job.GuildRowID != w.a.GuildRowID || job.DiscordGuildID == "" {
		t.Fatalf("channel job %+v", job)
	}
	if again, err := w.repo.ClaimChannel(w.ctx, now); err != nil || again != nil {
		t.Fatalf("second claim: %+v %v", again, err)
	}
	must(t, w.repo.ReleaseChannel(w.ctx, tk.ID, 1, now))
	if early, _ := w.repo.ClaimChannel(w.ctx, now.Add(30*time.Second)); early != nil {
		t.Fatal("retried before the wait was over")
	}
	if job, _ = w.repo.ClaimChannel(w.ctx, now.Add(61*time.Second)); job == nil || job.Attempts != 2 {
		t.Fatalf("retry %+v", job)
	}
	if ok, err := w.repo.SetChannel(w.ctx, tk.ID, "555555"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := w.repo.SetChannel(w.ctx, tk.ID, "666666"); err != nil || ok {
		t.Fatal("a second channel was recorded", err)
	}

	// Replies are posted in order, each once.
	post, err := w.repo.ClaimPost(w.ctx, now)
	must(t, err)
	if post == nil || post.Message.ID != m1.ID || *post.Ticket.DiscordChannelID != "555555" {
		t.Fatalf("first post %+v", post)
	}
	if early, _ := w.repo.ClaimPost(w.ctx, now); early != nil {
		t.Fatalf("message %d overtook a pending one", early.Message.ID)
	}
	must(t, w.repo.MarkPosted(w.ctx, m1.ID, "1"))
	if post, _ = w.repo.ClaimPost(w.ctx, now); post == nil || post.Message.ID != m2.ID {
		t.Fatalf("second post %+v", post)
	}
	// After the last attempt a reply ends as FAILED and stops blocking; it stays readable.
	_, err = w.db.Pool.Exec(w.ctx, `UPDATE support_ticket_messages SET post_attempts=$2 WHERE id=$1`, m2.ID, SupportMaxDiscordAttempts)
	must(t, err)
	must(t, w.repo.ReleasePost(w.ctx, m2.ID, SupportMaxDiscordAttempts, now))
	if p, _ := w.repo.ClaimPost(w.ctx, now.Add(48*time.Hour)); p != nil {
		t.Fatalf("a failed reply was claimed: %+v", p)
	}
	if m, _ := w.repo.Messages(w.ctx, w.scope(), tk.ID, 0, 50); len(m) != 2 {
		t.Fatalf("readable messages: %d", len(m))
	}

	// The channel goes 24 hours after closing, not before; the conversation stays.
	_, err = w.repo.Close(w.ctx, w.scope(), nil, tk.ID, "9", "SITE")
	must(t, err)
	if e, err := w.repo.ClaimExpiredChannel(w.ctx, now.Add(23*time.Hour)); err != nil || e != nil {
		t.Fatalf("removed early: %+v %v", e, err)
	}
	e, err := w.repo.ClaimExpiredChannel(w.ctx, now.Add(25*time.Hour))
	if err != nil || e == nil || e.Ticket.ID != tk.ID {
		t.Fatalf("expired %+v %v", e, err)
	}
	must(t, w.repo.ForgetChannel(w.ctx, tk.ID, "555555"))
	if c, _ := w.repo.ClaimChannel(w.ctx, now.Add(48*time.Hour)); c != nil {
		t.Fatal("a closed ticket got a new channel")
	}
}

func TestSupportChannelCapWaitsWithoutSpendingAttempts(t *testing.T) {
	w := newSupportWorld(t)
	_, err := w.db.Pool.Exec(w.ctx, `INSERT INTO shop_order_tickets(organization_id, installation_id, player_id, opened_by_discord_id, opened_via, reason, kind, status, category, subject, client_key, last_message_at, discord_channel_id)
SELECT $1,$2,$3,'x'||n,'SITE','r','GENERAL','WAITING_STAFF','BUG','Subject','cap-'||lpad(n::text,6,'0'),NOW(),'c'||n FROM generate_series(1,$4::int) n`,
		w.a.OrgID, w.a.InstallationID, w.playerB, SupportMaxChannelsPerGuild)
	must(t, err)
	tk := w.opened()
	now := time.Now().Add(time.Second)
	if j, err := w.repo.ClaimChannel(w.ctx, now); err != nil || j != nil {
		t.Fatalf("over the cap: %+v %v", j, err)
	}
	_, err = w.db.Pool.Exec(w.ctx, `UPDATE shop_order_tickets SET discord_channel_id=NULL, status='CLOSED', resolved_at=NOW() WHERE client_key='cap-000001'`)
	must(t, err)
	if j, err := w.repo.ClaimChannel(w.ctx, now); err != nil || j == nil || j.Ticket.ID != tk.ID || j.Attempts != 1 {
		t.Fatalf("after one was freed: %+v %v", j, err)
	}
}

func TestSupportTicketInGuild(t *testing.T) {
	w := newSupportWorld(t)
	tk := w.opened()
	var guild, foreign string
	must(t, w.db.Pool.QueryRow(w.ctx, `SELECT discord_guild_id FROM guilds WHERE id=$1`, w.a.GuildRowID).Scan(&guild))
	must(t, w.db.Pool.QueryRow(w.ctx, `SELECT discord_guild_id FROM guilds WHERE id=$1`, w.b.GuildRowID).Scan(&foreign))
	_, err := w.repo.TicketInGuild(w.ctx, tk.ID, foreign)
	wantIs(t, "a press in another Discord server", err, ErrSupportTicketNotFound)
	d, err := w.repo.TicketInGuild(w.ctx, tk.ID, guild)
	if err != nil || d.OpenerLinked {
		t.Fatalf("without a link: %+v %v", d, err)
	}
	_, err = w.db.Pool.Exec(w.ctx, `INSERT INTO player_links(guild_id, player_id, discord_user_id, status) VALUES($1,$2,$3,'VERIFIED')`, w.a.GuildRowID, w.playerA, w.me().DiscordID)
	must(t, err)
	if d, err = w.repo.TicketInGuild(w.ctx, tk.ID, guild); err != nil || !d.OpenerLinked {
		t.Fatalf("with a link: %+v %v", d, err)
	}
	// The category is stored beside the order tickets' setup without touching it.
	must(t, w.conf.SaveTicketDiscordSetup(w.ctx, w.a.GuildRowID, ShopTicketDiscordSetup{"1", "2", "3"}))
	must(t, w.repo.SaveSupportCategory(w.ctx, w.a.GuildRowID, "4"))
	must(t, w.conf.SaveTicketDiscordSetup(w.ctx, w.a.GuildRowID, ShopTicketDiscordSetup{"1", "2", "5"}))
	if c, _ := w.repo.SupportCategory(w.ctx, w.a.GuildRowID); c != "4" {
		t.Fatalf("support category %q", c)
	}
	if s, _ := w.conf.TicketDiscordSetup(w.ctx, w.a.GuildRowID); s != (ShopTicketDiscordSetup{"1", "2", "5"}) {
		t.Fatalf("order setup %+v", s)
	}
	if strings.TrimSpace(guild) == "" {
		t.Fatal("fixture without a Discord server id")
	}
}
