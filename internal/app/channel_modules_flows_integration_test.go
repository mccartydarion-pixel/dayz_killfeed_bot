//go:build integration

package app

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/bounties"
	"github.com/yourname/dayz-killfeed/internal/progression"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

func (w *moduleWorld) register(f installationFixture, user, name, tag string) moduleReply {
	return w.submit(f, user, "regsave", map[string]string{"name": name, "tag": tag, "about": "We play at night", "recruit": "invite only"})
}

func (w *moduleWorld) factionID(f installationFixture, tag string) int64 {
	return w.count(`SELECT COALESCE(MAX(id),0) FROM hub_factions WHERE installation_id=$1 AND tag=$2`, f.InstallationID, tag)
}

func TestModuleFactionRegistrationPostgres(t *testing.T) {
	w := newModuleWorld(t)
	f, lead, second, third := w.a1, w.players[0], w.players[1], w.players[2]
	w.setup(f)
	if r := w.press(f, lead, w.id(f, "reg"), nil); r.kind != replyModal || len(r.data.Components) > 5 {
		t.Fatalf("register opened %s", r.kind)
	}
	w.says(w.register(f, lead, "Night Wolves", "NW"), "you lead it")
	w.says(w.register(f, lead, "Other", "OT"), "isn't in a faction")
	w.says(w.register(f, second, "night wolves", "XX"), "already has that name")
	w.says(w.register(f, second, "Something", "nw"), "already has that tag")
	// The leader invites two people at once; someone outside the faction can't.
	users := func(ids ...string) pressOpt {
		return func(i *discordgo.InteractionCreate) {
			d := i.Data.(discordgo.MessageComponentInteractionData)
			d.Resolved.Users = map[string]*discordgo.User{}
			for _, id := range ids {
				d.Values = append(d.Values, id)
				d.Resolved.Users[id] = &discordgo.User{ID: id, Username: "u-" + id}
			}
			i.Data = d
		}
	}
	w.says(w.press(f, second, w.id(f, "invite"), nil, users(third)), "not in a faction")
	w.says(w.press(f, lead, w.id(f, "invite"), nil, users(second, third)), "2 invitations")
	w.says(w.press(f, lead, w.id(f, "invite"), nil, users(second)), "already has an invitation")
	inv := w.says(w.press(f, second, w.id(f, "inv"), nil), "Night Wolves")
	accept := inv.button(t, "Join")
	w.says(w.press(f, third, accept, nil), "already handled") // someone else's invitation
	w.says(w.press(f, second, accept, nil), "Welcome")
	w.says(w.press(f, second, accept, nil), "already handled")
	w.says(w.press(f, third, w.says(w.press(f, third, w.id(f, "inv"), nil), "Night").button(t, "Decline"), nil), "declined")
	if n := w.count(`SELECT COUNT(*) FROM hub_faction_members WHERE faction_id=$1`, w.factionID(f, "NW")); n != 2 {
		t.Fatalf("%d members", n)
	}
	panel := w.panel(f, "faction_rosters")
	w.says(panel, "Leader")
	w.says(w.press(f, third, panel.button(t, "Show a faction"), []string{fmt.Sprint(w.factionID(f, "NW"))}), "2 members")
	w.says(w.press(f, second, w.id(f, "regmine"), nil), "as member")
}

func TestModuleRegistrationApprovalPostgres(t *testing.T) {
	w := newModuleWorld(t)
	f, user := w.a1, w.players[0]
	w.setup(f)
	w.expect(w.do("PUT", w.url(f, "/settings"), f.OwnerDiscordID, map[string]any{"factions": map[string]any{"registrationApproval": true, "rankingMetric": "KILLS"}}), 200, "approval on")
	w.expect(w.do("POST", w.path(f, ""), user, map[string]any{"name": "Side Door", "tag": "SD", "recruitmentStatus": "OPEN"}), 409, "website create")
	w.says(w.register(f, user, "Night Wolves", "NW"), "with staff")
	w.says(w.register(f, user, "Another", "AN"), "already one waiting")
	w.says(w.register(f, w.players[1], "Night Wolves", "ZZ"), "already has that name")
	w.says(w.press(f, user, w.id(f, "regnext"), nil), "permission")
	review := w.says(w.press(f, "staff-1", w.id(f, "regnext"), nil, asStaff), "Night Wolves")
	ok := review.button(t, "Approve")
	w.says(w.press(f, user, ok, nil), "permission")
	w.says(w.press(f, "staff-1", ok, nil, asStaff), "approved")
	w.says(w.press(f, "staff-2", ok, nil, asStaff), "already handled")
	w.says(w.press(f, user, w.id(f, "regmine"), nil), "as leader")
	w.says(w.register(f, w.players[1], "Bears", "BR"), "with staff")
	mine := w.says(w.press(f, w.players[1], w.id(f, "regmine"), nil), "waiting for staff")
	w.says(w.press(f, w.players[1], mine.button(t, "Withdraw"), nil), "withdrawn")
	// With the channel off nobody could review, so the website may create again.
	w.expect(w.do("PUT", w.url(f, "/faction_registration"), f.OwnerDiscordID, map[string]any{"enabled": false}), 200, "off")
	w.expect(w.do("POST", w.path(f, ""), w.players[1], map[string]any{"name": "Side Door", "tag": "SD", "recruitmentStatus": "OPEN"}), 201, "website create again")
}

func TestModuleRankingsWarsHistoryPostgres(t *testing.T) {
	w := newModuleWorld(t)
	f, a, b, out := w.a1, w.players[0], w.players[1], w.players[2]
	w.setup(f)
	w.says(w.panel(f, "reigning_faction"), "No faction has fought yet")
	pa, pb := w.linkPlayer(f, a, "Alpha_One"), w.linkPlayer(f, b, "Bravo_Two")
	w.register(f, a, "Alpha", "AAA")
	w.register(f, b, "Bravo", "BBB")
	for n := 0; n < 3; n++ {
		w.insertKill(f, pa, time.Now().Add(time.Second), false)
	}
	w.insertKill(f, pb, time.Now().Add(time.Second), false)
	w.a.FactionHubStats.Invalidate(f.OrgID, f.InstallationID, w.factionID(f, "AAA"))
	w.says(w.panel(f, "reigning_faction"), "Alpha")
	board := w.says(w.panel(f, "faction_rankings"), "Alpha")
	// Yesterday Bravo was first: today's board shows the change.
	if _, err := w.a.DB.Pool.Exec(context.Background(), `INSERT INTO faction_rank_days(installation_id,metric,day,ranks) VALUES($1,'KILLS',(NOW() AT TIME ZONE 'UTC')::date-1,$2)`, f.InstallationID, fmt.Sprintf(`{"%d":2,"%d":1}`, w.factionID(f, "AAA"), w.factionID(f, "BBB"))); err != nil {
		t.Fatal(err)
	}
	if text := w.panel(f, "faction_rankings").text(); !strings.Contains(text, "▲ 1") || !strings.Contains(text, "▼ 1") {
		t.Fatalf("no position change: %s", text)
	}
	full := w.says(w.press(f, out, board.button(t, "Full rankings"), nil), "Page: 1 of 1")
	w.says(w.press(f, out, full.button(t, "Rank by"), []string{"KD"}), "K/D")
	w.says(w.press(f, out, w.id(f, "profile"), []string{fmt.Sprint(w.factionID(f, "AAA"))}), "Alpha")

	// Wars: only leaders, never themselves, one at a time, answered by the other side.
	declare := func(user, tag string) moduleReply { return w.submit(f, user, "warsave", map[string]string{"tag": tag}) }
	w.says(declare(out, "AAA"), "Only a faction's leader")
	w.says(declare(a, "[aaa]"), "itself")
	w.says(declare(a, "QQQ"), "No faction")
	w.says(declare(a, "BBB"), "declared")
	w.says(declare(b, "AAA"), "already have a war")
	if strings.Contains(fmt.Sprint(w.press(f, a, w.id(f, "warmine"), nil).data.Components), "warok") {
		t.Fatal("the challenger may not accept their own war")
	}
	accept := w.press(f, b, w.id(f, "warmine"), nil).button(t, "Accept")
	w.says(w.press(f, a, accept, nil), "Only the leader")
	w.says(w.press(f, out, accept, nil), "Only the leader")
	w.says(w.press(f, b, accept, nil), "The war is on")
	w.says(w.press(f, b, accept, nil), "changed since")
	w.says(w.panel(f, "war_declarations"), "Active wars")
	w.says(w.press(f, a, w.press(f, a, w.id(f, "warmine"), nil).button(t, "End"), nil), "over")
	w.says(w.press(f, out, w.id(f, "warhist"), nil), "Alpha")
	// A war of this server can't be touched from another Discord server.
	w.setup(w.b1)
	w.says(w.press(w.b1, a, w.id(w.b1, "warok", 1), nil), "no longer exists")

	hist := w.says(w.panel(f, "faction_history"), "founded")
	w.says(hist, "ended")
	w.says(hist, "took first place")
	w.says(w.press(f, out, hist.button(t, "Show one faction"), []string{fmt.Sprint(w.factionID(f, "BBB"))}), "Bravo")
	if err := func() error {
		_, err := w.a.FactionHub.DissolveFaction(context.Background(), f.OrgID, f.InstallationID, w.factionID(f, "BBB"))
		return err
	}(); err != nil {
		t.Fatal(err)
	}
	w.says(w.panel(f, "faction_history"), "disbanded")
}

func TestModuleTerritoryAndRaidsPostgres(t *testing.T) {
	w := newModuleWorld(t)
	f, lead, out := w.a1, w.players[0], w.players[1]
	w.setup(f)
	w.register(f, lead, "Alpha", "AAA")
	ts, err := w.a.Territory.Server(context.Background(), w.server(f))
	if err != nil {
		t.Fatal(err)
	}
	zone := progression.Zones(ts.MapKey)[0].Key
	w.says(w.panel(f, "territory_control"), "Nothing is detected automatically")
	w.says(w.press(f, out, w.id(f, "claim"), nil), "Only a faction's leader")
	claim := w.press(f, lead, w.id(f, "claim"), nil).button(t, "Choose a territory")
	w.says(w.press(f, lead, claim, []string{"nowhere"}), "no longer valid")
	w.says(w.press(f, lead, claim, []string{zone}), "with staff")
	w.says(w.press(f, lead, claim, []string{zone}), "already one waiting")
	w.says(w.press(f, lead, w.id(f, "terrnext"), nil), "permission")
	ok := w.press(f, "staff", w.id(f, "terrnext"), nil, asStaff).button(t, "Approve")
	w.says(w.press(f, "staff", ok, nil, asStaff), "now holds")
	w.says(w.press(f, "staff", ok, nil, asStaff), "already handled")
	w.says(w.panel(f, "territory_control"), "Alpha")
	w.says(w.press(f, lead, claim, []string{zone}), "already holds")
	w.says(w.press(f, "staff", w.id(f, "terrf", zone), []string{"0"}, asStaff), "Nobody")
	w.says(w.press(f, "staff", w.id(f, "terrf", zone), []string{fmt.Sprint(w.factionID(f, "AAA"))}, asStaff), "Alpha")
	w.says(w.press(f, out, w.id(f, "terrhist"), nil), "took")
	w.says(w.panel(f, "faction_history"), "took")

	raid := func(user string, fields map[string]string) moduleReply {
		all := map[string]string{"attacker": "AAA", "defender": "Solo base", "place": "near Tisy", "date": "", "proof": "https://example.com/clip"}
		for k, v := range fields {
			all[k] = v
		}
		return w.submit(f, user, "raidsave", all)
	}
	for _, place := range []string{"4512.3 / 10234.7", "x=4512 y=10234", "4512, 10234", "4512 10234", "<4512.31>"} {
		w.says(raid(out, map[string]string{"place": place}), "not its coordinates")
	}
	w.says(raid(out, map[string]string{"date": "yesterday"}), "year-month-day")
	w.says(raid(out, map[string]string{"date": "2019-01-01"}), "last 60 days")
	w.says(raid(out, map[string]string{"defender": "aaa"}), "must be different")
	sent := w.says(raid(out, nil), "with staff")
	w.says(w.press(f, lead, sent.button(t, "The raid succeeded"), nil), "already handled") // not theirs
	w.says(w.press(f, out, sent.button(t, "The raid succeeded"), nil), "Saved")
	raid(out, nil)
	raid(out, nil)
	w.says(raid(out, nil), "Too many")
	if strings.Contains(w.panel(f, "raid_reports").text(), "Tisy") {
		t.Fatal("an unconfirmed report is public")
	}
	review := w.says(w.press(f, "staff", w.id(f, "raidnext"), nil, asStaff), "https://example.com/clip")
	w.says(w.press(f, out, review.button(t, "Confirm"), nil), "permission")
	w.says(w.press(f, "staff", review.button(t, "Confirm"), nil, asStaff), "on the board")
	w.says(w.press(f, "staff", w.press(f, "staff", w.id(f, "raidnext"), nil, asStaff).button(t, "Decline"), nil, asStaff), "declined")
	panel := w.says(w.panel(f, "raid_reports"), "Tisy")
	if strings.Contains(panel.text(), "example.com") {
		t.Fatal("proof is public")
	}
	w.says(w.panel(f, "faction_history"), "raided")
}

func TestModuleRecruitmentPostgres(t *testing.T) {
	w := newModuleWorld(t)
	f, lead, seeker, other := w.a1, w.players[0], w.players[1], w.players[2]
	w.setup(f)
	w.register(f, lead, "Alpha", "AAA")
	w.says(w.panel(f, "faction_recruitment"), "apply first")
	w.expect(w.do("POST", w.path(f, fmt.Sprintf("/%d/applications", w.factionID(f, "AAA"))), seeker, map[string]any{"message": "Let me in"}), 201, "apply")
	w.says(w.press(f, other, w.id(f, "recnext"), nil), "Only a faction's leader")
	app := w.says(w.press(f, lead, w.id(f, "recnext"), nil), "Let me in")
	w.says(w.press(f, other, app.button(t, "Accept"), nil), "Only a faction's leader")
	w.says(w.press(f, lead, app.button(t, "Decline"), nil), "declined")
	w.expect(w.do("POST", w.path(f, fmt.Sprintf("/%d/applications", w.factionID(f, "AAA"))), seeker, map[string]any{"message": "Again"}), 201, "apply again")
	w.says(w.press(f, seeker, w.press(f, seeker, w.id(f, "recmine"), nil).button(t, "Withdraw"), nil), "withdrawn")

	w.linkPlayer(f, seeker, "Seeker_One")
	w.says(w.panel(f, "free_agents"), "Nobody is listed right now")
	w.says(w.submit(f, seeker, "lffsave", map[string]string{"exp": "900 hours @everyone", "style": "PvP", "when": "Evenings", "type": "Active", "contact": "DM me"}), "on the list")
	w.says(w.submit(f, seeker, "fasave", map[string]string{"when": "Weekends"}), "on the list")
	lff := w.panel(f, "looking_for_faction")
	w.says(w.says(lff, "Seeker\\_One"), "PlayStation")
	if strings.Contains(lff.text(), "@everyone") {
		t.Fatal("a mention got through")
	}
	if r := w.press(f, seeker, w.id(f, "lff"), nil); r.kind != replyModal {
		t.Fatal("no form")
	}
	seen := w.press(f, lead, lff.button(t, "See a post"), []string{fmt.Sprint(mustAppUserID(t, w.a, seeker))})
	invite := w.says(seen, "900 hours").button(t, "Invite to [AAA]")
	w.says(w.press(f, other, invite, nil), "not in a faction")
	w.says(w.press(f, lead, invite, nil), "has your invitation")
	w.says(w.press(f, other, w.id(f, "lffoff"), nil), "not on the list")
	w.says(w.press(f, seeker, w.press(f, seeker, w.id(f, "inv"), nil).button(t, "Join"), nil), "Welcome")
	// Joining takes them off both lists.
	w.says(w.panel(f, "looking_for_faction"), "Nobody is looking")
	w.says(w.panel(f, "free_agents"), "Nobody is listed right now")
	w.says(w.submit(f, seeker, "fasave", map[string]string{"when": "Weekends"}), "already in a faction")
	w.says(w.submit(f, other, "fasave", map[string]string{"when": "Weekends"}), "Link your gamertag")
	w.says(w.press(f, other, w.id(f, "faoff"), nil), "off the list")
}

func TestModuleTransfersPostgres(t *testing.T) {
	w := newModuleWorld(t)
	f, a, b := w.a1, w.players[0], w.players[1]
	w.setup(f)
	ask := func(user, to, amount string) moduleReply {
		return w.submit(f, user, "sendask", map[string]string{"to": to, "amount": amount})
	}
	w.says(ask(a, "Bravo_Two", "10"), "Link your gamertag")
	pa, pb := w.linkPlayer(f, a, "Alpha_One"), w.linkPlayer(f, b, "Bravo_Two")
	w.fund(f, pa, 1000)
	w.says(ask(a, "Bravo_Two", "-5"), "whole number")
	w.says(ask(a, "Bravo_Two", "10.5"), "whole number")
	w.says(ask(a, "Bravo_Two", "0"), "whole number")
	w.says(ask(a, "Nobody", "5"), "No player")
	w.says(ask(a, "alpha_one", "5"), "yourself")
	w.says(ask(a, "Bravo_Two", "1,001"), "more than you have")
	sure := w.says(ask(a, "bravo_two", "600"), "600 Champion Points").button(t, "Send")
	// Twelve presses at once move the points once.
	var wg sync.WaitGroup
	for n := 0; n < 12; n++ {
		wg.Add(1)
		go func() { defer wg.Done(); w.press(f, a, sure, nil) }()
	}
	wg.Wait()
	if x, y := w.balance(f, pa), w.balance(f, pb); x != 400 || y != 600 {
		t.Fatalf("balances %d and %d", x, y)
	}
	w.says(w.press(f, a, sure, nil), "Already sent")
	// The confirmation is useless to anyone else: it would send their own points, and there are
	// not enough. And an old or altered one is refused.
	w.says(w.press(f, a, w.id(f, "sendok", pb, 100, interactionID(time.Now().Add(-time.Hour))), nil), "expired")
	w.says(w.press(f, a, w.id(f, "sendok", pb, -100, interactionID(time.Now())), nil), "expired")
	w.says(w.press(f, a, w.id(f, "sendok", pa, 100, interactionID(time.Now())), nil), "yourself")
	// A player of another Discord server can't be paid.
	foreign := w.linkPlayer(w.b1, w.players[2], "Foreign")
	w.says(w.press(f, a, w.id(f, "sendok", foreign, 100, interactionID(time.Now())), nil), "isn't on this Discord server")
	// Competing transfers of the whole balance: only one can win. Both directions at once: no deadlock.
	for n := 0; n < 8; n++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			w.press(f, a, w.id(f, "sendok", pb, 400, fmt.Sprint(100000+n)+interactionID(time.Now())[6:]), nil)
		}()
		go func() {
			defer wg.Done()
			_, _ = w.a.EconomyChannels.Transfer(context.Background(), repository.TransferRequest{GuildID: w.guildOf(f), SenderID: pb, RecipientID: pa, Amount: 1, Key: fmt.Sprintf("back-%d", n)})
			_, _ = w.a.EconomyChannels.Transfer(context.Background(), repository.TransferRequest{GuildID: w.guildOf(f), SenderID: pa, RecipientID: pb, Amount: 300, Key: fmt.Sprintf("race-%d", n)})
		}()
	}
	wg.Wait()
	x, y := w.balance(f, pa), w.balance(f, pb)
	if x+y != 1000 || x < 0 || y < 0 {
		t.Fatalf("points appeared or vanished: %d + %d", x, y)
	}
	w.ledgerIntegrity(f)
	w.says(w.press(f, a, w.id(f, "sendold"), nil), "Bravo")
	if n := w.count(`SELECT COALESCE(MAX(lifetime_points),0) FROM player_points WHERE guild_id=$1 AND player_id=$2`, w.guildOf(f), pb); n != 0 {
		t.Fatalf("received points raised the leaderboard score to %d", n)
	}
	// Limits.
	w.expect(w.do("PUT", w.url(f, "/settings"), f.OwnerDiscordID, map[string]any{"economy": map[string]any{"transferMin": 10, "transferMax": 50, "transferDailyLimit": 5000, "playerBounties": false, "bountyMin": 1, "bountyMax": 0, "bountyDays": 7}}), 200, "limits")
	w.says(ask(b, "Alpha_One", "51"), "10 to 50")
	w.says(w.press(f, b, w.id(f, "sendok", pa, 51, interactionID(time.Now())), nil), "isn't allowed")
	if _, err := w.a.DB.Pool.Exec(context.Background(), `UPDATE guild_economy_settings SET transfer_daily_limit=10 WHERE guild_id=$1`, w.guildOf(f)); err != nil {
		t.Fatal(err)
	}
	w.says(w.press(f, b, w.id(f, "sendok", pa, 20, interactionID(time.Now())), nil), "daily limit")
	w.says(w.submit(f, b, "btyask", map[string]string{"to": "Alpha_One", "amount": "20"}), "can't place bounties")
}

func TestModuleBountiesPostgres(t *testing.T) {
	w := newModuleWorld(t)
	ctx := context.Background()
	f, a, b := w.a1, w.players[0], w.players[1]
	w.setup(f)
	guild, server := w.gameContext(f)
	pa, pb, target := w.linkPlayer(f, a, "Alpha_One"), w.linkPlayer(f, b, "Bravo_Two"), w.linkPlayer(f, w.players[2], "Target_X")
	w.fund(f, pa, 1000)
	ask := func(to, amount string) moduleReply {
		return w.submit(f, a, "btyask", map[string]string{"to": to, "amount": amount})
	}
	w.says(ask("Alpha_One", "200"), "on yourself")
	w.says(ask("Target_X", "99"), "from 100")
	w.says(ask("Target_X", "2000"), "more than you have")
	place := w.says(ask("Target_X", "300"), "300").button(t, "Place it")
	var wg sync.WaitGroup
	for n := 0; n < 10; n++ {
		wg.Add(1)
		go func() { defer wg.Done(); w.press(f, a, place, nil) }()
	}
	wg.Wait()
	if got := w.balance(f, pa); got != 700 {
		t.Fatalf("balance %d after one bounty", got)
	}
	if n := w.count(`SELECT COUNT(*) FROM bounties WHERE guild_id=$1`, guild); n != 1 {
		t.Fatalf("%d bounties", n)
	}
	w.says(w.panel(f, "bounties"), "Target\\_X")
	kill := func(killer, victim int64) {
		t.Helper()
		var id int64
		if err := w.a.DB.Pool.QueryRow(ctx, `INSERT INTO kills(guild_id,server_id,session_id,event_fingerprint,killer_player_id,victim_player_id,weapon_display,event_time) VALUES($1,$2,'s',$3,$4,$5,'M4',NOW()) RETURNING id`, guild, server, fmt.Sprintf("mb-%d", time.Now().UnixNano()), killer, victim).Scan(&id); err != nil {
			t.Fatal(err)
		}
		for n := 0; n < 2; n++ { // the same kill offered twice pays once
			if _, err := w.a.BountyService.ClaimForKill(ctx, bounties.KillInput{GuildID: guild, ServerID: server, VictimPlayerID: victim, KillerPlayerID: killer, KillID: id, At: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}
	}
	kill(pa, target) // the placer can't take their own money back this way
	if w.balance(f, pa) != 700 {
		t.Fatal("the placer collected their own bounty")
	}
	kill(pb, target)
	kill(pb, target)
	if got := w.balance(f, pb); got != 300 {
		t.Fatalf("the hunter has %d", got)
	}
	if n := w.count(`SELECT lifetime_points FROM player_points WHERE guild_id=$1 AND player_id=$2`, guild, pb); n != 0 {
		t.Fatalf("a player's bounty raised the leaderboard score by %d", n)
	}
	w.says(w.press(f, a, w.id(f, "btymine"), nil), "collected by")
	// An unclaimed one comes back once, however many sweeps run.
	w.says(w.press(f, a, ask("Target_X", "500").button(t, "Place it"), nil), "Your balance is 200")
	if _, err := w.a.DB.Pool.Exec(ctx, `UPDATE bounties SET expires_at=NOW()-interval '1 minute' WHERE guild_id=$1 AND status='ACTIVE'`, guild); err != nil {
		t.Fatal(err)
	}
	if _, err := w.a.BountyService.Sweep(ctx, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	for n := 0; n < 5; n++ {
		wg.Add(1)
		go func() { defer wg.Done(); w.a.refundPlayerBounties(ctx) }()
	}
	wg.Wait()
	if got := w.balance(f, pa); got != 700 {
		t.Fatalf("balance %d after the refund, want 700", got)
	}
	w.says(w.press(f, a, w.id(f, "btymine"), nil), "points returned")
	w.ledgerIntegrity(f)
}

func TestModuleDailyRichListAndPanelsPostgres(t *testing.T) {
	w := newModuleWorld(t)
	ctx := context.Background()
	f, a := w.a1, w.players[0]
	w.setup(f)
	guild, server := w.gameContext(f)
	w.says(w.press(f, a, w.id(f, "daily"), nil), "Link your gamertag")
	pa := w.linkPlayer(f, a, "Alpha_One")
	w.says(w.press(f, a, w.id(f, "daily"), nil), "aren't set up")
	set, err := w.a.Upgrades.Settings(ctx, server)
	if err != nil {
		t.Fatal(err)
	}
	set.DailyLoginCredits, set.DailyLoginStreakBonus = 100, 10
	if _, err := w.a.Upgrades.SaveSettings(ctx, server, set, "test", time.Now()); err != nil {
		t.Fatal(err)
	}
	w.says(w.press(f, a, w.id(f, "daily"), nil), "hasn't seen you")
	for n := 0; n < 3; n++ {
		if _, err := w.a.DB.Pool.Exec(ctx, `INSERT INTO player_daily_activity(guild_id,server_id,player_id,day,observed_seconds,sessions,first_seen_at,last_seen_at) VALUES($1,$2,$3,(NOW() AT TIME ZONE 'UTC')::date-$4::int,600,1,NOW()-$4::int*interval '1 day',NOW()-$4::int*interval '1 day')`, guild, server, pa, n); err != nil {
			t.Fatal(err)
		}
	}
	w.says(w.press(f, a, w.id(f, "dailyget"), nil), "3 days in a row")
	var wg sync.WaitGroup
	for n := 0; n < 10; n++ {
		wg.Add(1)
		go func() { defer wg.Done(); w.press(f, a, w.id(f, "daily"), nil) }()
	}
	wg.Wait()
	// The automatic payment of the same day finds it paid.
	w.a.runDailyPlayReward(ctx, guild, repository.UpgradeServer{ServerID: server, Settings: set}, time.Now().UTC())
	if got := w.balance(f, pa); got != 120 {
		t.Fatalf("balance %d, want one reward of 120", got)
	}
	w.says(w.press(f, a, w.id(f, "daily"), nil), "already received")
	w.says(w.press(f, a, w.id(f, "dailyold"), nil), "120")

	w.says(w.panel(f, "rich_list"), "Alpha\\_One")
	w.says(w.press(f, a, w.press(f, a, w.id(f, "richme"), nil).button(t, "Hide me"), nil), "hidden")
	if strings.Contains(w.panel(f, "rich_list").text(), "Alpha") {
		t.Fatal("a hidden player is listed")
	}
	w.says(w.press(f, a, w.press(f, a, w.id(f, "richme"), nil).button(t, "Show me"), nil), "back on the list")
	guide := w.says(w.panel(f, "economy_guide"), "Play each day: 100 Champion Points")
	if strings.Contains(guide.text(), "challenge") {
		t.Fatal("the guide names something that is off")
	}
	w.says(w.panel(f, "daily_rewards"), "160 Champion Points from day 7")
	w.says(w.panel(f, "economy_commands"), "/economy balance")
	w.says(w.panel(f, "money_transfers"), "from 1")

	// A suspended Champion account can't act.
	if _, err := w.a.DB.Pool.Exec(ctx, `UPDATE app_users SET banned_at=NOW() WHERE discord_user_id=$1`, a); err != nil {
		t.Fatal(err)
	}
	w.says(w.press(f, a, w.id(f, "richme"), nil), "suspended")
}
