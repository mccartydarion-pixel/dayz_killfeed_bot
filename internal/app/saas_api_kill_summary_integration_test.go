//go:build integration

package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// GET .../admin/kill-summary over a real PostgreSQL (docs/KILL_SUMMARY.md): the window and its
// boundaries, which time a kill is counted at, replay protection, server and tenant scope, and
// who may read it. Every row is synthetic.

var killSummarySeq atomic.Int64

type killSummaryWorld struct {
	*clientAdminWorld
	at             time.Time // the fixed observation instant
	killer, victim int64
}

func newKillSummaryWorld(t *testing.T) *killSummaryWorld {
	t.Helper()
	w := newClientAdminWorld(t)
	at := time.Now().UTC().Truncate(time.Second)
	w.a.killSummaryClock = func() time.Time { return at }
	return &killSummaryWorld{clientAdminWorld: w, at: at, killer: w.seedPlayer("SummaryAlpha"), victim: w.seedPlayer("SummaryBravo")}
}

// kill inserts one kills row on server: eventAt nil leaves event_time NULL (every ADM-sourced
// kill today), createdAt is the persisted time.
func (w *killSummaryWorld) kill(guildID, serverID int64, eventAt *time.Time, createdAt time.Time) {
	w.t.Helper()
	if _, err := w.a.DB.Pool.Exec(context.Background(), `
INSERT INTO kills(guild_id,server_id,session_id,event_fingerprint,killer_player_id,victim_player_id,weapon_display,event_time,created_at)
VALUES($1,$2,'kill-summary',$3,$4,$5,'M4-A1',$6,$7)`,
		guildID, serverID, fmt.Sprintf("kill-summary-%d-%d", time.Now().UnixNano(), killSummarySeq.Add(1)), w.killer, w.victim, eventAt, createdAt); err != nil {
		w.t.Fatal(err)
	}
}

// ago inserts a kill on the installation's own server, persisted (and timed) d before the observation.
func (w *killSummaryWorld) ago(d time.Duration) { w.kill(w.guildID, w.serverID, nil, w.at.Add(-d)) }

func (w *killSummaryWorld) summary() killSummaryResponse {
	w.t.Helper()
	rr := w.call(w.a.handleKillSummary, http.MethodGet, w.path("/kill-summary"), w.f.OwnerDiscordID, nil, nil)
	if rr.Code != http.StatusOK {
		w.t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	out := decodeBody[killSummaryResponse](w.t, rr)
	var sum int64
	for _, n := range out.Buckets {
		sum += n
	}
	if len(out.Buckets) != 12 || sum != out.Total || out.WindowHours != 12 || out.ServerID != w.serverID ||
		out.ObservedAt != w.at.Format(time.RFC3339) || out.WindowStart != w.at.Add(-12*time.Hour).Format(time.RFC3339) {
		w.t.Fatalf("contract broken (12 buckets, sum = total, one observation): %+v", out)
	}
	return out
}

func wantBuckets(t *testing.T, got killSummaryResponse, want [12]int64) {
	t.Helper()
	var total int64
	for i, n := range want {
		total += n
		if got.Buckets[i] != n {
			t.Fatalf("bucket %d = %d, want %d (all: %v, want %v)", i, got.Buckets[i], n, got.Buckets, want)
		}
	}
	if got.Total != total {
		t.Fatalf("total %d, want %d", got.Total, total)
	}
}

func TestKillSummaryZeroOneThirteenAndMany(t *testing.T) {
	w := newKillSummaryWorld(t)
	wantBuckets(t, w.summary(), [12]int64{})

	w.ago(30 * time.Minute)
	wantBuckets(t, w.summary(), [12]int64{11: 1})

	// Thirteen: more than the twelve-item list the website used to count from.
	for i := 0; i < 12; i++ {
		w.ago(time.Duration(i)*time.Hour + 45*time.Minute)
	}
	wantBuckets(t, w.summary(), [12]int64{1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 2})

	// Many: 40 more in each of three hours.
	for i := 0; i < 40; i++ {
		step := time.Duration(i) * time.Second
		w.ago(10*time.Minute + step)
		w.ago(5*time.Hour + 10*time.Minute + step)
		w.ago(11*time.Hour + 10*time.Minute + step)
	}
	out := w.summary()
	wantBuckets(t, out, [12]int64{41, 1, 1, 1, 1, 1, 41, 1, 1, 1, 1, 42})
	if out.Total != 133 {
		t.Fatalf("total %d, want 133", out.Total)
	}
}

func TestKillSummaryExactWindowAndBucketBoundaries(t *testing.T) {
	w := newKillSummaryWorld(t)
	us := time.Microsecond
	w.ago(0)                 // exactly at the observation: last bucket
	w.ago(-us)               // after the observation: not counted
	w.ago(time.Hour - us)    // just inside the last hour: bucket 11
	w.ago(time.Hour)         // exactly one hour old: the end of bucket 10
	w.ago(time.Hour + us)    // bucket 10
	w.ago(11 * time.Hour)    // exactly eleven hours old: the end of bucket 0
	w.ago(11*time.Hour + us) // bucket 0
	w.ago(12*time.Hour - us) // the oldest instant still inside: bucket 0
	w.ago(12 * time.Hour)    // exactly at the window start: outside (start is exclusive)
	w.ago(12*time.Hour + us) // outside
	w.ago(13 * time.Hour)    // outside
	w.ago(-30 * time.Minute) // a clock ahead of the server: not counted
	w.ago(11*time.Hour - us) // bucket 1
	w.ago(10 * time.Hour)    // exactly ten hours old: the end of bucket 1
	w.ago(10*time.Hour - us) // bucket 2
	wantBuckets(t, w.summary(), [12]int64{0: 3, 1: 2, 2: 1, 10: 2, 11: 2})
}

func TestKillSummaryCountsAtTheLogTimeWhenThereIsOne(t *testing.T) {
	w := newKillSummaryWorld(t)
	at := func(d time.Duration) *time.Time { v := w.at.Add(-d); return &v }
	// Delayed ingestion: the line is 5 h 30 min old but was only persisted now.
	w.kill(w.guildID, w.serverID, at(5*time.Hour+30*time.Minute), w.at)
	// The line is 13 h old, persisted now: outside the window although created_at is inside.
	w.kill(w.guildID, w.serverID, at(13*time.Hour), w.at)
	// No log time at all: counted at the persisted time (2 h 30 min ago).
	w.kill(w.guildID, w.serverID, nil, w.at.Add(-(2*time.Hour + 30*time.Minute)))
	// Log time inside, persisted "later than now" (another process' clock): still the log time.
	w.kill(w.guildID, w.serverID, at(20*time.Minute), w.at.Add(time.Minute))
	wantBuckets(t, w.summary(), [12]int64{6: 1, 9: 1, 11: 1})
}

func TestKillSummaryCountsAReplayedLineOnce(t *testing.T) {
	w := newKillSummaryWorld(t)
	kills := repository.NewKillRepository(w.a.DB.Pool)
	at := w.at.Add(-90 * time.Minute)
	rec := repository.KillRecord{GuildID: w.guildID, ServerID: w.serverID, SessionID: "s",
		Fingerprint:    fmt.Sprintf("kill-summary-replay-%d", time.Now().UnixNano()),
		KillerPlayerID: w.killer, VictimPlayerID: w.victim, WeaponRaw: "M4A1", WeaponDisplay: "M4-A1", EventTime: &at}
	if err := kills.InsertKill(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	// The same log line read again (restart, source replay): refused by the stored identity.
	if err := kills.InsertKill(context.Background(), rec); !errors.Is(err, repository.ErrDuplicate) {
		t.Fatalf("a replayed line must be refused as a duplicate, got %v", err)
	}
	wantBuckets(t, w.summary(), [12]int64{10: 1})
}

func TestKillSummaryCountsTheRowsTheRecentKillsReadLists(t *testing.T) {
	w := newKillSummaryWorld(t)
	for i := 0; i < 7; i++ {
		w.ago(time.Duration(i)*time.Hour + 5*time.Minute)
	}
	// Rows the recent list shows too although they are not player-versus-player.
	if _, err := w.a.DB.Pool.Exec(context.Background(), `
INSERT INTO kills(guild_id,server_id,session_id,event_fingerprint,killer_player_id,victim_player_id,created_at)
VALUES($1,$2,'kill-summary',$3,$4,$4,$5), ($1,$2,'kill-summary',$6,NULL,$4,$5)`,
		w.guildID, w.serverID, fmt.Sprintf("ks-self-%d", time.Now().UnixNano()), w.killer, w.at.Add(-time.Minute), fmt.Sprintf("ks-nokiller-%d", time.Now().UnixNano())); err != nil {
		t.Fatal(err)
	}
	rr := w.call(w.a.handleAntiCheatOverview, http.MethodGet, w.path("/anti-cheat/overview"), w.f.OwnerDiscordID, nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("recent kills read: %d %s", rr.Code, rr.Body.String())
	}
	listed := decodeBody[caseObservationResponse](t, rr).RecentEvents
	var inWindow int64
	for _, e := range listed {
		ts, err := time.Parse(time.RFC3339, e.Timestamp)
		if err != nil {
			t.Fatal(err)
		}
		if ts.After(w.at.Add(-12*time.Hour)) && !ts.After(w.at) {
			inWindow++
		}
	}
	if got := w.summary().Total; got != inWindow || got != 9 {
		t.Fatalf("summary total %d, the recent list has %d rows in the same window, want 9", got, inWindow)
	}
}

func TestKillSummaryIsScopedToOneServerAndOneTenant(t *testing.T) {
	w := newKillSummaryWorld(t)
	ctx := context.Background()
	w.ago(10 * time.Minute)

	// A second server of the SAME guild.
	var otherServer int64
	if err := w.a.DB.Pool.QueryRow(ctx, `
INSERT INTO game_servers(guild_id,provider,provider_service_id,game,platform,status,organization_id)
VALUES($1,'NITRADO',$2,'dayz','PLAYSTATION','ACTIVE',$3) RETURNING id`,
		w.guildID, fmt.Sprintf("ks-other-%d", time.Now().UnixNano()), w.f.OrgID).Scan(&otherServer); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		w.kill(w.guildID, otherServer, nil, w.at.Add(-time.Duration(i+1)*time.Minute))
	}
	// A kill of this guild with no server at all.
	if _, err := w.a.DB.Pool.Exec(ctx, `INSERT INTO kills(guild_id,session_id,event_fingerprint,created_at) VALUES($1,'kill-summary',$2,$3)`,
		w.guildID, fmt.Sprintf("ks-noserver-%d", time.Now().UnixNano()), w.at.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	// Another customer: its own organization, guild, server and installation.
	other := buildInstallationFixture(t, w.a, w.verifier)
	var otherGuild, foreignServer int64
	if err := w.a.DB.Pool.QueryRow(ctx, `SELECT c.guild_id FROM installations i JOIN discord_guild_connections c ON c.id=i.discord_guild_connection_id WHERE i.id=$1`, other.InstallationID).Scan(&otherGuild); err != nil {
		t.Fatal(err)
	}
	if err := w.a.DB.Pool.QueryRow(ctx, `
INSERT INTO game_servers(guild_id,provider,provider_service_id,game,platform,status,organization_id)
VALUES($1,'NITRADO',$2,'dayz','PLAYSTATION','ACTIVE',$3) RETURNING id`,
		otherGuild, fmt.Sprintf("ks-foreign-%d", time.Now().UnixNano()), other.OrgID).Scan(&foreignServer); err != nil {
		t.Fatal(err)
	}
	if _, err := w.a.DB.Pool.Exec(ctx, `UPDATE installations SET game_server_id=$1 WHERE id=$2`, foreignServer, other.InstallationID); err != nil {
		t.Fatal(err)
	}
	var foreignPlayer int64
	if err := w.a.DB.Pool.QueryRow(ctx, `INSERT INTO players(guild_id,dayz_player_id,display_name) VALUES($1,$2,'Foreign') RETURNING id`,
		otherGuild, fmt.Sprintf("ks-foreign-%d", time.Now().UnixNano())).Scan(&foreignPlayer); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := w.a.DB.Pool.Exec(ctx, `INSERT INTO kills(guild_id,server_id,session_id,event_fingerprint,killer_player_id,created_at) VALUES($1,$2,'kill-summary',$3,$4,$5)`,
			otherGuild, foreignServer, fmt.Sprintf("ks-foreign-%d-%d", time.Now().UnixNano(), i), foreignPlayer, w.at.Add(-time.Duration(i+1)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}

	wantBuckets(t, w.summary(), [12]int64{11: 1})

	// The other customer reads its own three, never this one's.
	otherPV := map[string]string{"organizationID": fmt.Sprint(other.OrgID), "installationID": fmt.Sprint(other.InstallationID)}
	rr := w.call(w.a.handleKillSummary, http.MethodGet, "/x", other.OwnerDiscordID, nil, otherPV)
	if rr.Code != http.StatusOK {
		t.Fatalf("other tenant's own read: %d %s", rr.Code, rr.Body.String())
	}
	if got := decodeBody[killSummaryResponse](t, rr); got.Total != 3 || got.ServerID != foreignServer {
		t.Fatalf("other tenant: %+v, want its own 3", got)
	}

	// Wrong installation: this owner asking for the other customer's installation, either way round.
	for name, pv := range map[string]map[string]string{
		"own organization, foreign installation": {"installationID": fmt.Sprint(other.InstallationID)},
		"foreign organization, own installation": {"organizationID": fmt.Sprint(other.OrgID)},
		"an installation that does not exist":    {"installationID": "999999999"},
	} {
		if rr := w.call(w.a.handleKillSummary, http.MethodGet, "/x", w.f.OwnerDiscordID, nil, pv); rr.Code != http.StatusNotFound {
			t.Fatalf("%s: expected 404, got %d: %s", name, rr.Code, rr.Body.String())
		}
	}
	// The other customer's owner is nobody on this installation.
	if rr := w.call(w.a.handleKillSummary, http.MethodGet, w.path("/kill-summary"), other.OwnerDiscordID, nil, nil); rr.Code != http.StatusForbidden {
		t.Fatalf("a foreign owner must be refused, got %d: %s", rr.Code, rr.Body.String())
	}
}

// The summary grants nothing the recent-kills read does not: every actor gets the same answer
// from both routes.
func TestKillSummaryHasTheAccessOfTheRecentKillsRead(t *testing.T) {
	w := newKillSummaryWorld(t)
	w.ago(time.Minute)
	suffix := time.Now().UnixNano()
	stranger := syncUser(t, w.a, fmt.Sprintf("ks-stranger-%d", suffix), "Stranger")
	gatekeeper := syncUser(t, w.a, fmt.Sprintf("ks-gatekeeper-%d", suffix), "Gatekeeper")
	moderator := syncUser(t, w.a, fmt.Sprintf("ks-moderator-%d", suffix), "Moderator")
	w.mapRole(gatekeeper.DiscordUserID, fmt.Sprintf("9%d1", suffix%1e9), "GATEKEEPER")
	w.mapRole(moderator.DiscordUserID, fmt.Sprintf("9%d2", suffix%1e9), "MODERATOR")

	for _, c := range []struct {
		name, actor string
		want        int
	}{
		{"owner", w.f.OwnerDiscordID, http.StatusOK},
		{"moderator", moderator.DiscordUserID, http.StatusOK},
		{"gatekeeper (below the capability)", gatekeeper.DiscordUserID, http.StatusForbidden},
		{"no role on this server", stranger.DiscordUserID, http.StatusForbidden},
		{"no acting user", "", http.StatusUnauthorized},
	} {
		recent := w.call(w.a.handleAntiCheatOverview, http.MethodGet, w.path("/anti-cheat/overview"), c.actor, nil, nil)
		summary := w.call(w.a.handleKillSummary, http.MethodGet, w.path("/kill-summary"), c.actor, nil, nil)
		if summary.Code != c.want || recent.Code != summary.Code {
			t.Fatalf("%s: summary %d, recent kills %d, want both %d: %s", c.name, summary.Code, recent.Code, c.want, summary.Body.String())
		}
		if c.want != http.StatusOK && (strings.Contains(summary.Body.String(), "buckets") || strings.Contains(summary.Body.String(), "total")) {
			t.Fatalf("%s: a refusal must carry no counts: %s", c.name, summary.Body.String())
		}
	}
	if rr := w.call(w.a.handleKillSummary, http.MethodGet, w.path("/kill-summary"), gatekeeper.DiscordUserID, nil, nil); !strings.Contains(rr.Body.String(), "ADMIN_FORBIDDEN") {
		t.Fatalf("denial code: %s", rr.Body.String())
	}
}

func TestKillSummaryWithoutAServerOrADatabaseIsAnErrorNotZero(t *testing.T) {
	w := newKillSummaryWorld(t)
	w.ago(time.Minute)
	ctx := context.Background()

	// A failing read (a cancelled request) is a 500, never twelve zeros.
	w.a.killSummary = failingKillSummaryStore{}
	if rr := w.call(w.a.handleKillSummary, http.MethodGet, w.path("/kill-summary"), w.f.OwnerDiscordID, nil, nil); rr.Code != http.StatusInternalServerError || strings.Contains(rr.Body.String(), "buckets") {
		t.Fatalf("failed read: %d %s", rr.Code, rr.Body.String())
	}
	w.a.killSummary = nil

	// An installation with no DayZ server selected: the recent-kills read answers 400, so does this.
	if _, err := w.a.DB.Pool.Exec(ctx, `UPDATE installations SET game_server_id=NULL WHERE id=$1`, w.f.InstallationID); err != nil {
		t.Fatal(err)
	}
	recent := w.call(w.a.handleAntiCheatOverview, http.MethodGet, w.path("/anti-cheat/overview"), w.f.OwnerDiscordID, nil, nil)
	rr := w.call(w.a.handleKillSummary, http.MethodGet, w.path("/kill-summary"), w.f.OwnerDiscordID, nil, nil)
	if rr.Code != http.StatusBadRequest || recent.Code != rr.Code || strings.Contains(rr.Body.String(), "buckets") {
		t.Fatalf("no server selected: summary %d, recent %d, want 400: %s", rr.Code, recent.Code, rr.Body.String())
	}
}

type failingKillSummaryStore struct{}

func (failingKillSummaryStore) KillsPerHour(context.Context, int64, int64, time.Time, int) ([]int64, error) {
	return nil, context.Canceled
}

// A count carries no player data: reading it leaves no audit row (the recent-kills list, which
// names players, keeps writing its own).
func TestKillSummaryWritesNoAuditRowAndIsRateLimitedAsARead(t *testing.T) {
	w := newKillSummaryWorld(t)
	ctx := context.Background()
	audits := func() (n int) {
		if err := w.a.DB.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM admin_audit_log WHERE installation_id=$1`, w.f.InstallationID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	before := audits()
	w.summary()
	w.summary()
	if after := audits(); after != before {
		t.Fatalf("the summary wrote %d audit rows", after-before)
	}

	w.a.saasAdminReadLimiter = newSaaSRateLimiter(time.Minute, 2)
	w.summary()
	w.summary()
	if rr := w.call(w.a.handleKillSummary, http.MethodGet, w.path("/kill-summary"), w.f.OwnerDiscordID, nil, nil); rr.Code != http.StatusTooManyRequests || strings.Contains(rr.Body.String(), "buckets") {
		t.Fatalf("third read inside the limit window: %d %s", rr.Code, rr.Body.String())
	}
}

// The repository refuses a window it was not built for, and answers the hours asked for.
func TestKillsPerHourRepositoryWindow(t *testing.T) {
	w := newKillSummaryWorld(t)
	repo := repository.NewKillSummaryRepository(w.a.DB.Pool)
	ctx := context.Background()
	w.ago(30 * time.Minute)
	w.ago(3*time.Hour + 30*time.Minute)
	for _, hours := range []int{0, -1, repository.MaxKillSummaryHours + 1} {
		if _, err := repo.KillsPerHour(ctx, w.guildID, w.serverID, w.at, hours); err == nil {
			t.Fatalf("hours=%d must be refused", hours)
		}
	}
	got, err := repo.KillsPerHour(ctx, w.guildID, w.serverID, w.at, 3)
	if err != nil || len(got) != 3 || got[0] != 0 || got[1] != 0 || got[2] != 1 {
		t.Fatalf("3-hour window: %v %v", got, err)
	}
	// The same instant asked twice gives the same answer (one observation, no clock inside the query).
	a1, _ := repo.KillsPerHour(ctx, w.guildID, w.serverID, w.at, 12)
	a2, _ := repo.KillsPerHour(ctx, w.guildID, w.serverID, w.at, 12)
	if fmt.Sprint(a1) != fmt.Sprint(a2) || a1[11] != 1 || a1[8] != 1 {
		t.Fatalf("repeatable read: %v vs %v", a1, a2)
	}
}
