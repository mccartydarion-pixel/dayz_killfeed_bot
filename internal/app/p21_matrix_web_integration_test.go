//go:build integration

package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/adminrepo"
	"github.com/yourname/dayz-killfeed/internal/config"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/health"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/routing"
	"github.com/yourname/dayz-killfeed/internal/server"
	"github.com/yourname/dayz-killfeed/internal/servers"
)

// Phase 2.1, section 10 "Compatibility and product coverage": one cell of the mixed-version
// matrix, run for real on both sides.
//
// The bot side is this tree's own routes - registerRuntimeStatusAPI, registerSaaSAPI and
// registerAdminAPI, as App.New registers them - on a loopback listener over the disposable
// database, with a fake Discord (fakeDiscordVerifier, an in-memory panel board, a feed sender
// that never answers). The website side is a website checkout's own typed client, server actions
// and readers, started by testdata/p21matrix/driver.ts with only Next's session and cookie
// plumbing replaced; its fetch is fenced to 127.0.0.1.
//
// Which website: P21_WEBSITE_DIR (a checkout with node_modules) and P21_MATRIX_SITE (a label,
// "candidate" or "baseline", used in the expectations). Which bot: the tree this file is compiled
// in; p21MatrixBot says which (p21_matrix_flavor_*_integration_test.go). The same file is copied,
// uncommitted, into a checkout of the baseline bot for the two baseline-bot cells.
//
// Every observation is logged as one line "P21MATRIX|bot|site|step|json". No id, token or message
// body is logged. Without P21_WEBSITE_DIR the test is skipped and says so (a local harness).
//
// The held-card part waits in real time for the feed's own two-minute rules (the nonce trust and
// the hold before a card steps aside); nothing is shortened. The whole test therefore takes
// about five minutes.

type p21MatrixSite struct {
	t      *testing.T
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	out    *bufio.Reader
	seq    int
	stderr *strings.Builder
	mu     sync.Mutex
}

func p21MatrixStartSite(t *testing.T, dir, bot string) *p21MatrixSite {
	t.Helper()
	tsx := filepath.Join(dir, "node_modules", "tsx", "dist", "cli.mjs")
	if _, err := os.Stat(tsx); err != nil {
		t.Fatalf("the website checkout at P21_WEBSITE_DIR has no installed dependencies (%v)", err)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	script, err := filepath.Abs(filepath.Join("testdata", "p21matrix", "driver.ts"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, tsx, script)
	cmd.Dir = dir
	// A clean environment: nothing inherited that names a real service or database.
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "SystemRoot=" + os.Getenv("SystemRoot"), "TEMP=" + os.Getenv("TEMP"), "TMP=" + os.Getenv("TMP"),
		"NODE_ENV=test", "P21_BOT_URL=" + bot,
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	s := &p21MatrixSite{t: t, cmd: cmd, stdin: stdin, out: bufio.NewReaderSize(stdout, 1<<20), stderr: &strings.Builder{}}
	cmd.Stderr = s.stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill() // this test's own child, by its handle
		}
	})
	return s
}

// p21MatrixOut is one answer of the website driver.
type p21MatrixOut map[string]any

func (o p21MatrixOut) str(key string) string { s, _ := o[key].(string); return s }
func (o p21MatrixOut) is(key string) bool    { b, _ := o[key].(bool); return b }
func (o p21MatrixOut) obj(key string) p21MatrixOut {
	m, _ := o[key].(map[string]any)
	return m
}
func (o p21MatrixOut) list(key string) []any { l, _ := o[key].([]any); return l }
func (o p21MatrixOut) json() string {
	b, _ := json.Marshal(o)
	return string(b)
}

// ask runs one command as one signed-in person with one cookie jar, and returns the answer.
func (s *p21MatrixSite) ask(actor string, cookies map[string]string, command map[string]any) p21MatrixOut {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	command["id"], command["actor"], command["cookies"] = s.seq, actor, cookies
	line, _ := json.Marshal(command)
	if _, err := s.stdin.Write(append(line, '\n')); err != nil {
		s.t.Fatalf("website driver: %v\nstderr:\n%s", err, s.stderr.String())
	}
	type read struct {
		out p21MatrixOut
		err error
	}
	got := make(chan read, 1)
	go func() {
		for {
			text, err := s.out.ReadString('\n')
			if strings.HasPrefix(text, "P21_OUT ") {
				var out p21MatrixOut
				if jerr := json.Unmarshal([]byte(strings.TrimPrefix(strings.TrimSpace(text), "P21_OUT ")), &out); jerr != nil {
					got <- read{err: jerr}
					return
				}
				got <- read{out: out}
				return
			}
			if err != nil {
				got <- read{err: err}
				return
			}
		}
	}()
	select {
	case r := <-got:
		if r.err != nil {
			s.t.Fatalf("website driver stopped: %v\nstderr:\n%s", r.err, s.stderr.String())
		}
		return r.out
	case <-time.After(90 * time.Second):
		s.t.Fatalf("website driver did not answer %v\nstderr:\n%s", command["op"], s.stderr.String())
		return nil
	}
}

// p21NoAnswer is a Discord that never answers a send: no message is created and no reply comes.
// It cannot read a channel either, so nothing can prove whether a card arrived.
type p21NoAnswer struct {
	mu    sync.Mutex
	sends int
}

func (d *p21NoAnswer) ChannelMessagesBulkDelete(string, []string, ...discordgo.RequestOption) error {
	return nil
}

func (d *p21NoAnswer) ChannelMessageSendComplex(string, *discordgo.MessageSend, ...discordgo.RequestOption) (*discordgo.Message, error) {
	d.mu.Lock()
	d.sends++
	d.mu.Unlock()
	return nil, &net.OpError{Op: "read", Net: "tcp", Err: errors.New("i/o timeout")}
}

type p21MatrixWorld struct {
	t                        *testing.T
	a                        *App
	verifier                 *fakeDiscordVerifier
	base                     string
	a1, b1                   installationFixture
	serverID                 int64
	admin                    string // ADMIN of organization A
	member                   string // MEMBER of organization A
	dual                     string // ADMIN of organization A and of organization B
	chBounty, chNew, chOther string
}

func (w *p21MatrixWorld) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.a.DB.Pool.Exec(context.Background(), sql, args...); err != nil {
		w.t.Fatal(err)
	}
}

func (w *p21MatrixWorld) routeChannel(key string) string {
	w.t.Helper()
	routes, err := w.a.SaaSChannelRoutes.ListForInstallation(context.Background(), w.a1.OrgID, w.a1.InstallationID)
	if err != nil {
		w.t.Fatal(err)
	}
	for _, rt := range routes {
		if rt.RouteKey == key {
			return rt.ChannelID
		}
	}
	return ""
}

func newP21MatrixWorld(t *testing.T) *p21MatrixWorld {
	t.Helper()
	a, verifier := saasIntegrationApp(t)
	// The database must be the disposable one this harness was given.
	var port int
	var name, user string
	if err := a.DB.Pool.QueryRow(context.Background(), `select inet_server_port(), current_database(), current_user`).Scan(&port, &name, &user); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(name, "champion_p21_matrix") {
		t.Fatalf("this harness writes only to its own disposable database champion_p21_matrix*, not %s on port %d as %s", name, port, user)
	}
	a.Permissions = repository.NewPermissionsRepository(a.DB.Pool)
	a.AdminAudit = repository.NewAuditRepository(a.DB.Pool)
	a.ClientAdmin = repository.NewClientAdminRepository(a.DB.Pool)
	a.Servers = repository.NewServerRepository(a.DB.Pool)
	a.Bounties = repository.NewBountyRepository(a.DB.Pool)
	a.Factions = repository.NewFactionRepository(a.DB.Pool)
	a.Streaks = repository.NewStreakRepository(a.DB.Pool)
	a.Seasons = repository.NewSeasonRepository(a.DB.Pool)
	a.PlatformOps = repository.NewPlatformOpsRepository(a.DB.Pool)
	a.Kills = repository.NewKillRepository(a.DB.Pool)
	a.GuildRoutePanels = repository.NewGuildRoutePanelRepository(a.DB.Pool)
	a.ChannelRoutes = routing.NewResolver(a.SaaSChannelRoutes, time.Hour)
	a.HealthRegistry = health.NewRegistry()
	a.adminSaaS = adminrepo.New(a.DB.Pool)
	a.Config.AdminDiscordIDs = []string{adminFounderID}
	// The website signs its user in before every request; the limits meant for one browser
	// would refuse this harness, which is every browser at once.
	a.saasSyncLimiter = newSaaSRateLimiter(time.Hour, 100000)
	a.saasAdminReadLimiter = newSaaSRateLimiter(time.Hour, 100000)
	a.saasAdminActionLimiter = newSaaSRateLimiter(time.Hour, 100000)
	a.saasDiscordVerifyLimiter = newSaaSRateLimiter(time.Hour, 100000)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port = ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	srv, err := server.New(&config.Config{Port: fmt.Sprint(port), WebsiteAPISecret: "test-secret"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.HTTPServer = srv
	// The routes exactly as App.New registers them.
	a.registerRuntimeStatusAPI()
	a.registerSaaSAPI()
	a.registerAdminAPI()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.ListenAndServe(ctx) }()
	t.Cleanup(func() {
		cancel()
		shutdown, c := context.WithTimeout(context.Background(), 2*time.Second)
		defer c()
		_ = srv.Shutdown(shutdown)
	})

	w := &p21MatrixWorld{t: t, a: a, verifier: verifier, base: fmt.Sprintf("http://127.0.0.1:%d", port)}
	w.a1 = buildInstallationFixture(t, a, verifier)
	advanceFixtureToServerSelected(t, a, w.a1)
	w.b1 = buildInstallationFixture(t, a, verifier)
	if err := a.DB.Pool.QueryRow(context.Background(), `SELECT game_server_id FROM installations WHERE id=$1`, w.a1.InstallationID).Scan(&w.serverID); err != nil {
		t.Fatalf("the installation's game server: %v", err)
	}
	a.Config.DiscordGuildID = w.a1.DiscordGuildID // this process serves organization A's Discord server
	a.discordReady = func() bool { return true }
	a.ownerOpsReady = func() bool { return true }
	a.WorkerManager = servers.NewWorkerManager(func(ctx context.Context, _ int64) error { <-ctx.Done(); return nil })
	t.Cleanup(a.WorkerManager.StopAll)
	if err := a.WorkerManager.Start(context.Background(), w.serverID); err != nil {
		t.Fatal(err)
	}
	w.exec(`UPDATE installations SET status='READY', setup_completed_at=NOW() WHERE id=$1`, w.a1.InstallationID)
	w.exec(`UPDATE discord_guild_connections SET bot_installed=TRUE WHERE id IN ($1,$2)`, w.a1.ConnectionID, w.b1.ConnectionID)

	suffix := time.Now().UnixNano()
	w.admin = syncUser(t, a, fmt.Sprintf("p21m-admin-%d", suffix), "Admin").DiscordUserID
	w.member = syncUser(t, a, fmt.Sprintf("p21m-member-%d", suffix), "Member").DiscordUserID
	w.dual = syncUser(t, a, fmt.Sprintf("p21m-dual-%d", suffix), "Dual").DiscordUserID
	for _, m := range []struct {
		org  int64
		user string
		role string
	}{{w.a1.OrgID, w.admin, "ADMIN"}, {w.a1.OrgID, w.member, "MEMBER"}, {w.a1.OrgID, w.dual, "ADMIN"}, {w.b1.OrgID, w.dual, "ADMIN"}} {
		w.exec(`INSERT INTO organization_members(organization_id, user_id, role) VALUES($1,$2,$3)`, m.org, mustAppUserID(t, a, m.user), m.role)
	}

	run := fmt.Sprintf("p21m-%d-", suffix)
	chKill, chAlerts, chStaff := run+"kill", run+"alerts", run+"staff"
	w.chBounty, w.chNew, w.chOther = run+"bounty", run+"new", run+"other"
	text := discordgo.ChannelTypeGuildText
	seedGuildChannels(verifier, w.a1.DiscordGuildID,
		fakeGuildChannel{ID: chKill, Name: "killfeed", Type: text},
		fakeGuildChannel{ID: w.chBounty, Name: "bounties", Type: text},
		fakeGuildChannel{ID: w.chNew, Name: "bounties-new", Type: text},
		fakeGuildChannel{ID: w.chOther, Name: "elsewhere", Type: text},
		fakeGuildChannel{ID: chStaff, Name: "STAFF", Type: discordgo.ChannelTypeGuildCategory, Private: true},
		fakeGuildChannel{ID: chAlerts, Name: "alerts", Type: text, ParentID: chStaff},
	)
	for _, ch := range verifier.channels[w.a1.DiscordGuildID] {
		verifier.channelFound[w.a1.DiscordGuildID+"|"+ch.ID] = true
	}
	if rr := saveChannelRoutes(t, a, w.a1.OrgID, w.a1.InstallationID, w.a1.OwnerDiscordID, map[string]string{
		"KILLFEED": chKill, "BOUNTY": w.chBounty, "HEATMAPS": w.chBounty, "ADMIN_ALERTS": chAlerts,
	}); rr.Code != http.StatusOK {
		t.Fatalf("seed routes: %d %s", rr.Code, rr.Body.String())
	}
	return w
}

// p21MatrixRaw is the bot's own answer, read by this test with the shared secret and no identity
// (the runtime status route reads none): what the bot sends, before any website reader.
func (w *p21MatrixWorld) raw(path string) (int, map[string]any) {
	w.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, w.base+path, nil)
	req.Header.Set("Authorization", "Bearer test-secret")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestP21MatrixWebsiteAgainstLoopbackBot(t *testing.T) {
	siteDir, siteName := os.Getenv("P21_WEBSITE_DIR"), os.Getenv("P21_MATRIX_SITE")
	if siteDir == "" {
		t.Skip("P21_WEBSITE_DIR is not set: no website is run against this bot here (local harness, see the file comment)")
	}
	if siteName != "candidate" && siteName != "baseline" {
		t.Fatalf("P21_MATRIX_SITE must say which website P21_WEBSITE_DIR is: candidate or baseline, got %q", siteName)
	}
	candidateBot, candidateSite := p21MatrixBot == "candidate", siteName == "candidate"
	w := newP21MatrixWorld(t)
	site := p21MatrixStartSite(t, siteDir, w.base)
	var problems []string
	want := func(ok bool, format string, args ...any) {
		t.Helper()
		if !ok {
			problems = append(problems, fmt.Sprintf(format, args...))
			t.Errorf(format, args...)
		}
	}
	note := func(step string, out p21MatrixOut) {
		t.Helper()
		t.Logf("P21MATRIX|%s|%s|%s|%s", p21MatrixBot, siteName, step, out.json())
	}
	owner, inst := w.a1.OwnerDiscordID, w.a1.InstallationID
	hubOrg := func(org int64) map[string]string { return map[string]string{"champion_hub_org": fmt.Sprint(org)} }

	// The feed that will hold a card starts now, so that its two-minute rules run while the
	// other steps do.
	silent := &p21NoAnswer{}
	feed := discord.NewRotatingFeed(silent, nil, "", func(*discord.GuildSetup) string { return "p21m-feed" }, 5*time.Second, 50)
	feed.SetRouteChannelResolver(func() string { return "p21m-feed" })
	feed.SetDeliveryScope(discord.Deliveries.Activate(w.serverID))
	feed.SetMode(discord.FeedModeImmediate)
	feedCtx, stopFeed := context.WithCancel(context.Background())
	go feed.Run(feedCtx)
	w.a.addRotatingFeed(feed)
	t.Cleanup(func() { stopFeed(); feed.WaitDone(); w.a.removeRotatingFeeds(feed) })
	feedStarted := time.Now()
	feed.Enqueue(&discordgo.MessageEmbed{Title: "p21 matrix card"})

	// --- what this website has -------------------------------------------------------------------
	features := site.ask(owner, nil, map[string]any{"op": "features"})
	note("features", features)
	want(features.is("ok"), "the website's client could not be made: %s", features.json())
	want(features.is("clientRepairChannelRoute") == candidateSite && features.is("actionRepairChampionChannelRoute") == candidateSite,
		"route repair on the %s website: %s", siteName, features.json())

	// --- channels/layout: routeFaults -----------------------------------------------------------
	p21MatrixStartPanels(t, w)
	before := site.ask(owner, nil, map[string]any{"op": "layout", "installation": inst})
	note("layout before any fault (owner)", before)
	want(before.is("ok") && before.str("source") == "V2", "the layout read must work in every cell: %s", before.json())
	want(before.is("routeFaultsKept") == (candidateBot && candidateSite), "routeFaults is shown only by the candidate website reading the candidate bot: %s", before.json())
	if candidateBot && candidateSite {
		want(len(before.list("faults")) == 0 && before["faults"] != nil, "no fault is known yet, and that is reported as an empty list: %s", before.json())
	}

	p21MatrixBreakBountyChannel(t, w)
	faulted := site.ask(owner, nil, map[string]any{"op": "layout", "installation": inst})
	note("layout with the bounty channel deleted (owner)", faulted)
	want(faulted.is("ok") && faulted.str("source") == "V2", "the layout read must still work: %s", faulted.json())
	if candidateBot && candidateSite {
		faults := faulted.list("faults")
		want(len(faults) == 1, "one fault for the deleted channel: %s", faulted.json())
		if len(faults) == 1 {
			f := p21MatrixOut(faults[0].(map[string]any))
			want(f.str("routeKey") == "BOUNTY" && f.str("reason") == "CHANNEL_NOT_FOUND" && f.str("permittedAction") == "REASSIGN_CHANNEL" &&
				f.is("hasLastAttemptAt") && f.is("hasNextRetryAt") && len(f.list("sharedWith")) == 1, "the diagnosis as the website reads it (it reads reason, not the coarser class the bot also sends): %s", f.json())
		}
	} else {
		want(!faulted.is("routeFaultsKept"), "no routeFaults in this cell: %s", faulted.json())
	}
	asMember := site.ask(w.member, nil, map[string]any{"op": "layout", "installation": inst})
	note("layout (member, not a manager)", asMember)
	want(asMember.is("ok") && !asMember.is("routeFaultsKept"), "a member who is not a manager is shown no route faults: %s", asMember.json())
	otherOwner := site.ask(w.b1.OwnerDiscordID, nil, map[string]any{"op": "layout", "installation": w.b1.InstallationID})
	note("layout (another organization's owner, own installation)", otherOwner)
	want(otherOwner.is("ok") && len(otherOwner.list("faults")) == 0, "another customer sees none of this installation's faults: %s", otherOwner.json())
	crossTenant := site.ask(w.b1.OwnerDiscordID, nil, map[string]any{"op": "layout", "installation": inst})
	note("layout (another organization's owner, this installation)", crossTenant)
	want(!crossTenant.is("ok") && crossTenant["faults"] == nil, "another organization's owner cannot read this installation's layout: %s", crossTenant.json())

	// Tenant switching: one person in both organizations; the Server Hub cookie says which.
	inA := site.ask(w.dual, hubOrg(w.a1.OrgID), map[string]any{"op": "layout", "installation": inst})
	note("tenant switch: hub = A, installation of A", inA)
	want(inA.is("ok") && inA.is("routeFaultsKept") == (candidateBot && candidateSite), "the member of both reads A while the hub is A: %s", inA.json())
	stale := site.ask(w.dual, hubOrg(w.b1.OrgID), map[string]any{"op": "layout", "installation": inst})
	note("tenant switch: hub = B, a stale page still asks for A's installation", stale)
	want(!stale.is("ok") && stale["faults"] == nil, "after switching to B a stale page must not read A's installation through B: %s", stale.json())
	inB := site.ask(w.dual, hubOrg(w.b1.OrgID), map[string]any{"op": "layout", "installation": w.b1.InstallationID})
	note("tenant switch: hub = B, installation of B", inB)
	want(inB.is("ok") && len(inB.list("faults")) == 0, "B's layout carries none of A's faults: %s", inB.json())

	// --- POST channels/route-repair ---------------------------------------------------------------
	routeBefore := w.routeChannel("BOUNTY")
	preview := func(actor string, cookies map[string]string, handle, channel string) p21MatrixOut {
		return site.ask(actor, cookies, map[string]any{"op": "repairPreview", "installation": inst, "routeKey": "BOUNTY", "channelId": channel, "handle": handle})
	}
	confirm := func(actor string, cookies map[string]string, handle string) p21MatrixOut {
		return site.ask(actor, cookies, map[string]any{"op": "repairConfirm", "installation": inst, "handle": handle})
	}
	switch {
	case !candidateSite:
		got := preview(owner, nil, "none", w.chNew)
		note("route repair on a website without it", got)
		want(got.is("absent") && len(got.list("sent")) == 0, "the baseline website has no route repair and sends nothing: %s", got.json())
	case !candidateBot:
		got := preview(owner, nil, "old", w.chNew)
		note("route repair preview against a bot without the endpoint", got)
		want(got.str("phase") == "REFUSED" && !got.is("again") && strings.Contains(got.str("message"), "Nothing was changed"), "a bot without route repair: a plain refusal that says nothing changed: %s", got.json())
		want(w.routeChannel("BOUNTY") == routeBefore, "the route must be untouched")
	default:
		refusedMember := preview(w.member, nil, "m", w.chNew)
		note("route repair preview (member, not a manager)", refusedMember)
		want(refusedMember.str("phase") == "REFUSED" && !refusedMember.is("again") && strings.Contains(refusedMember.str("message"), "only an owner or admin"), "a non-manager is refused: %s", refusedMember.json())
		wrongOrg := preview(w.dual, hubOrg(w.b1.OrgID), "x", w.chNew)
		note("route repair preview (hub = B, installation of A)", wrongOrg)
		want(wrongOrg.str("phase") == "REFUSED" && strings.Contains(wrongOrg.str("message"), "Nothing was changed"), "the wrong organization is refused: %s", wrongOrg.json())
		wrongTenant := preview(w.b1.OwnerDiscordID, nil, "y", w.chNew)
		note("route repair preview (another organization's owner)", wrongTenant)
		want(wrongTenant.str("phase") == "REFUSED", "another tenant is refused: %s", wrongTenant.json())

		good := preview(owner, nil, "p1", w.chNew)
		note("route repair preview (owner)", good)
		plan := good.obj("plan")
		want(good.str("phase") == "PREVIEW" && good.is("canConfirm") && plan.str("action") == "REASSIGN_CHANNEL" && plan.is("hasConfirmToken") && !plan.is("applied") && len(good.list("shared")) == 1,
			"the preview as the website reads it: %s", good.json())
		want(w.routeChannel("BOUNTY") == routeBefore, "a preview changes nothing")

		// Permission revoked between preview and confirmation; then the same confirmation again.
		w.verifier.missing[w.a1.DiscordGuildID+"|"+w.chNew] = []string{"Send Messages"}
		revoked := confirm(owner, nil, "p1")
		note("confirm after the bot lost Send Messages in the chosen channel", revoked)
		want(revoked.str("phase") == "REFUSED" && revoked.is("again") && strings.Contains(revoked.str("message"), "Nothing was changed"), "refused, and the preview is void: %s", revoked.json())
		delete(w.verifier.missing, w.a1.DiscordGuildID+"|"+w.chNew)
		replay := confirm(owner, nil, "p1")
		note("the refused confirmation sent again", replay)
		want(replay.str("phase") == "REFUSED" && replay.is("again"), "a refused confirmation cannot be replayed: %s", replay.json())
		want(w.routeChannel("BOUNTY") == routeBefore, "refused confirmations change nothing")

		// A manager who lost the role between preview and confirmation.
		byAdmin := preview(w.admin, nil, "p2", w.chNew)
		want(byAdmin.str("phase") == "PREVIEW", "an organization admin can preview: %s", byAdmin.json())
		w.exec(`UPDATE organization_members SET role='MEMBER' WHERE organization_id=$1 AND user_id=$2`, w.a1.OrgID, mustAppUserID(t, w.a, w.admin))
		demoted := confirm(w.admin, nil, "p2")
		note("confirm after the manager lost the role", demoted)
		want(demoted.str("phase") == "REFUSED" && !demoted.is("again") && strings.Contains(demoted.str("message"), "only an owner or admin"), "a manager who lost the role cannot confirm: %s", demoted.json())
		w.exec(`UPDATE organization_members SET role='ADMIN' WHERE organization_id=$1 AND user_id=$2`, w.a1.OrgID, mustAppUserID(t, w.a, w.admin))

		// Somebody else's preview.
		mine := preview(owner, nil, "p3", w.chNew)
		want(mine.str("phase") == "PREVIEW", "preview: %s", mine.json())
		stolen := confirm(w.admin, nil, "p3")
		note("confirm of another person's preview", stolen)
		want(stolen.str("phase") == "REFUSED" && stolen.is("again"), "a preview is confirmed only by the person it was shown to: %s", stolen.json())

		// The route changed elsewhere after the preview (and back).
		staleRoute := preview(owner, nil, "p4", w.chNew)
		want(staleRoute.str("phase") == "PREVIEW", "preview: %s", staleRoute.json())
		p21MatrixMoveRouteAndBack(t, w)
		changed := confirm(owner, nil, "p4")
		note("confirm after the route was changed elsewhere", changed)
		want(changed.str("phase") == "REFUSED" && changed.is("again"), "a route changed since the preview refuses the old confirmation: %s", changed.json())
		want(w.routeChannel("BOUNTY") == routeBefore, "still the route as it was")

		// Deployment overlap: the bot restarts between preview and confirmation (previews are in memory).
		overDeploy := preview(owner, nil, "p5", w.chNew)
		want(overDeploy.str("phase") == "PREVIEW", "preview: %s", overDeploy.json())
		p21MatrixRestartBot(t, w)
		afterRestart := confirm(owner, nil, "p5")
		note("confirm after the bot restarted", afterRestart)
		want(afterRestart.str("phase") == "REFUSED" && afterRestart.is("again"), "a preview from before a restart is refused, not applied: %s", afterRestart.json())
		want(w.routeChannel("BOUNTY") == routeBefore, "still the route as it was")

		// The confirmed repair, and its duplicate.
		final := preview(owner, nil, "p6", w.chNew)
		want(final.str("phase") == "PREVIEW" && final.is("canConfirm"), "preview: %s", final.json())
		applied := confirm(owner, nil, "p6")
		note("confirm (owner)", applied)
		want(applied.str("phase") == "APPLIED" && applied.is("applied") && applied.str("refresh") != "", "the repair is applied: %s", applied.json())
		want(w.routeChannel("BOUNTY") == w.chNew && w.routeChannel("HEATMAPS") == w.chBounty, "exactly the one route moved: BOUNTY and HEATMAPS")
		duplicate := confirm(owner, nil, "p6")
		note("the same confirmation sent twice", duplicate)
		want(duplicate.str("phase") == "REFUSED" && duplicate.is("again"), "a duplicate confirmation is refused: %s", duplicate.json())
		want(w.routeChannel("BOUNTY") == w.chNew, "the duplicate changed nothing")
		p21MatrixSyncPanels(t, w)
		healed := site.ask(owner, nil, map[string]any{"op": "layout", "installation": inst})
		note("layout after the repair and the panel's own next pass", healed)
		want(healed.is("ok") && healed["faults"] != nil && len(healed.list("faults")) == 0, "no fault remains once the panel is up: %s", healed.json())
	}

	// --- runtime status and platform health: episodes -------------------------------------------------
	name := fmt.Sprintf("adm_source_%d", w.serverID)
	w.a.HealthRegistry.Set(health.Component{Name: name, State: health.Healthy, Message: "reading"})
	w.a.HealthRegistry.Set(health.Component{Name: name, State: health.Degraded, Message: "no new log lines"})
	w.a.HealthRegistry.Set(health.Component{Name: name, State: health.Healthy, Message: "reading"})
	code, rawRuntime := w.raw(fmt.Sprintf("/api/runtime/status?discord_guild_id=%s&server_id=%d", w.a1.DiscordGuildID, w.serverID))
	rawHealth, _ := rawRuntime["health"].(map[string]any)
	_, botSendsEpisodes := rawHealth["episodes"]
	t.Logf("P21MATRIX|%s|%s|bot answer GET /api/runtime/status|{\"status\":%d,\"healthHasEpisodes\":%v}", p21MatrixBot, siteName, code, botSendsEpisodes)
	want(code == http.StatusOK && botSendsEpisodes == candidateBot, "health.episodes is sent by the candidate bot only (status %d, sent %v)", code, botSendsEpisodes)
	runtime := site.ask(owner, nil, map[string]any{"op": "runtime", "guild": w.a1.DiscordGuildID, "server": w.serverID})
	note("website reader of /api/runtime/status", runtime)
	want(runtime.is("ok") && runtime.is("available"), "the website's runtime status read works whatever the bot adds: %s", runtime.json())
	adminHealth := site.ask(adminFounderID, nil, map[string]any{"op": "adminHealth", "platformOwner": true})
	note("website reader of /api/admin/health (platform owner)", adminHealth)
	want(adminHealth.is("ok") && adminHealth.obj("healthFull") != nil && adminHealth.obj("healthFull").str("overall") != "", "the Owner Hub health read works whatever the bot adds: %s", adminHealth.json())
	notOwner := site.ask(owner, nil, map[string]any{"op": "adminHealth"})
	note("website reader of /api/admin/health (a customer)", notOwner)
	want(!notOwner.is("ok"), "a customer is refused platform health: %s", notOwner.json())

	// --- server-status: held, heldReason, unresolved, oldestUnresolvedAt, timestamps --------------------------
	status := func(step string) p21MatrixOut {
		w.a.serverStatusFacts = nil // skip the 20 second cache between steps
		out := site.ask(owner, nil, map[string]any{"op": "status", "installation": inst})
		note(step, out)
		return out
	}
	early := status("server-status while the unanswered card is still inside the nonce trust")
	want(early.is("ok") && early.obj("killfeed") != nil, "server status: %s", early.json())
	await := func(what string, limit time.Duration, done func(discord.FeedHealth) bool) discord.FeedHealth {
		t.Helper()
		deadline := time.Now().Add(limit)
		for {
			h := feed.Health()
			if done(h) {
				return h
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: not reached %s after the feed started; feed health %+v, sends %d", what, time.Since(feedStarted).Round(time.Second), h, silent.sends)
			}
			time.Sleep(2 * time.Second)
		}
	}
	h := await("a held card", 4*time.Minute, func(h discord.FeedHealth) bool { return h.Held > 0 })
	t.Logf("P21MATRIX|%s|%s|feed health when the card is held|{\"afterSeconds\":%d,\"pending\":%d,\"uncertain\":%d,\"held\":%d,\"heldReason\":%q,\"unresolved\":%d}",
		p21MatrixBot, siteName, int(time.Since(feedStarted).Seconds()), h.Pending, h.Uncertain, h.Held, h.HeldReason, h.Unresolved)
	held := status("server-status with a held card")
	kf := held.obj("killfeed")
	if candidateSite {
		want(kf["held"] == float64(h.Held) && kf.str("heldReason") == h.HeldReason, "the candidate website reads held and heldReason as the bot sent them: %s", held.json())
	} else {
		_, has := kf["held"]
		want(held.is("ok") && !has, "the baseline website drops the held fields without failing: %s", held.json())
	}
	h = await("a card that stepped aside", 4*time.Minute, func(h discord.FeedHealth) bool { return h.Unresolved > 0 })
	t.Logf("P21MATRIX|%s|%s|feed health when the card stepped aside|{\"afterSeconds\":%d,\"pending\":%d,\"uncertain\":%d,\"held\":%d,\"heldReason\":%q,\"unresolved\":%d,\"hasOldestUnresolvedAt\":%v}",
		p21MatrixBot, siteName, int(time.Since(feedStarted).Seconds()), h.Pending, h.Uncertain, h.Held, h.HeldReason, h.Unresolved, !h.OldestUnresolvedAt.IsZero())
	aside := status("server-status with a card that stepped aside")
	kf = aside.obj("killfeed")
	if candidateSite {
		want(kf["unresolved"] == float64(h.Unresolved) && kf.str("oldestUnresolvedAt") == "<time>" && kf.str("heldReason") == h.HeldReason, "the candidate website reads unresolved, its age and the reason: %s", aside.json())
	} else {
		_, has := kf["unresolved"]
		want(aside.is("ok") && !has, "the baseline website drops the unresolved fields without failing: %s", aside.json())
	}
	if silent.sends == 0 {
		t.Fatal("the feed never tried to send")
	}
	t.Logf("P21MATRIX|%s|%s|result|{\"problems\":%d}", p21MatrixBot, siteName, len(problems))
}
