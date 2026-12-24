//go:build integration

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// L05: the access matrix of the handlers whose checks repeat each other (zone create/update/
// delete, player stats and ranked progress, channel setup and route save). One row per request:
// who asked, for which installation, and what came back: status, error code, response shape, the
// audit rows written and the rows changed. The rows are compared with l05MatrixGolden below, so
// any change to an outcome, an audit event or a write shows up as a diff of that table.
//
// The world: organization A with installations a1 and a2 in ONE Discord server (each with its own
// game server), organization C with installation c in another Discord server.
//
// Set L05_MATRIX_OUT to a file path to write the recorded rows there.

type l05World struct {
	t  *testing.T
	a  *App
	v  *fakeDiscordVerifier
	a1 installationFixture
	a2 installationFixture
	c  installationFixture
	// actor name -> Discord user id ("" = no acting user).
	actors map[string]string
	rows   []string
}

func (w *l05World) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.a.DB.Pool.Exec(context.Background(), sql, args...); err != nil {
		w.t.Fatal(err)
	}
}

func (w *l05World) int64(sql string, args ...any) int64 {
	w.t.Helper()
	var n int64
	if err := w.a.DB.Pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

func (w *l05World) status(f installationFixture) string {
	w.t.Helper()
	var s string
	if err := w.a.DB.Pool.QueryRow(context.Background(), `SELECT status FROM installations WHERE id=$1`, f.InstallationID).Scan(&s); err != nil {
		w.t.Fatal(err)
	}
	return s
}

func (w *l05World) guildAndServer(f installationFixture) (guild, server int64) {
	w.t.Helper()
	if err := w.a.DB.Pool.QueryRow(context.Background(), `SELECT c.guild_id, COALESCE(i.game_server_id,0) FROM installations i JOIN discord_guild_connections c ON c.id=i.discord_guild_connection_id WHERE i.id=$1`, f.InstallationID).Scan(&guild, &server); err != nil {
		w.t.Fatal(err)
	}
	return
}

func (w *l05World) attachServer(f installationFixture) {
	w.t.Helper()
	guild, _ := w.guildAndServer(f)
	server := w.int64(`INSERT INTO game_servers(guild_id, provider, provider_service_id, game, platform, status, organization_id) VALUES($1,'NITRADO',$2,'dayz','PLAYSTATION','ACTIVE',$3) RETURNING id`,
		guild, fmt.Sprintf("l05-%d", time.Now().UnixNano()), f.OrgID)
	w.exec(`UPDATE installations SET game_server_id=$1 WHERE id=$2`, server, f.InstallationID)
}

func (w *l05World) user(name string) string {
	w.t.Helper()
	id := syncUser(w.t, w.a, fmt.Sprintf("l05-%s-%d", name, time.Now().UnixNano()), name).DiscordUserID
	w.actors[name] = id
	return id
}

// giveRole gives the actor a Discord role in f's Discord server and maps that role to level on f.
func (w *l05World) giveRole(actor string, f installationFixture, level string) string {
	w.t.Helper()
	role := fmt.Sprintf("l05-role-%s-%d", strings.ToLower(level), f.InstallationID)
	if w.v.memberRoles == nil {
		w.v.memberRoles = map[string]map[string][]string{}
	}
	if w.v.memberRoles[f.DiscordGuildID] == nil {
		w.v.memberRoles[f.DiscordGuildID] = map[string][]string{}
	}
	id := w.actors[actor]
	w.v.memberRoles[f.DiscordGuildID][id] = append(w.v.memberRoles[f.DiscordGuildID][id], role)
	if _, err := w.a.Permissions.Set(context.Background(), f.InstallationID, role, level, mustAppUserID(w.t, w.a, f.OwnerDiscordID)); err != nil {
		w.t.Fatal(err)
	}
	return role
}

// forgetRoles drops the short Discord role cache, as its 15 seconds running out does.
func (w *l05World) forgetRoles() {
	w.a.discordRoleCacheMu.Lock()
	w.a.discordRoleCache = nil
	w.a.discordRoleCacheMu.Unlock()
}

func newL05World(t *testing.T) *l05World {
	t.Helper()
	a, v := saasIntegrationApp(t)
	a.Permissions = repository.NewPermissionsRepository(a.DB.Pool)
	a.AdminAudit = repository.NewAuditRepository(a.DB.Pool)
	a.ClientAdmin = repository.NewClientAdminRepository(a.DB.Pool)
	a.Zones = repository.NewZoneRepository(a.DB.Pool)
	a.SaaSPlayer = repository.NewPlayerServerRepository(a.DB.Pool)
	a.ActivityRepository = repository.NewActivityRepository(a.DB.Pool)
	a.Ranked = repository.NewRankedRepository(a.DB.Pool)
	a.saasAdminActionLimiter = newSaaSRateLimiter(time.Hour, 100000)
	a.saasAdminReadLimiter = newSaaSRateLimiter(time.Hour, 100000)

	w := &l05World{t: t, a: a, v: v, actors: map[string]string{"anonymous": ""}}
	w.a1 = buildInstallationFixture(t, a, v)
	w.c = buildInstallationFixture(t, a, v)
	w.attachServer(w.a1)
	w.attachServer(w.c)
	// a2: a second installation of organization A in the SAME Discord server, own game server.
	w.a2 = w.a1
	w.a2.InstallationID = w.int64(`INSERT INTO installations(organization_id, discord_guild_connection_id, status) VALUES($1,$2,'NOT_STARTED') RETURNING id`, w.a1.OrgID, w.a1.ConnectionID)
	w.exec(`INSERT INTO installation_setup_progress(installation_id) VALUES($1)`, w.a2.InstallationID)
	w.exec(`INSERT INTO installation_settings(installation_id) VALUES($1)`, w.a2.InstallationID)
	w.attachServer(w.a2)
	// Every installation is past the Discord, Nitrado and server steps, as one that reaches the
	// channel step is: a1 and c are being set up, a2 is already READY.
	for _, f := range []installationFixture{w.a1, w.a2, w.c} {
		w.exec(`UPDATE installation_setup_progress SET current_step='CHANNELS', discord_completed=TRUE, nitrado_completed=TRUE, server_selected=TRUE WHERE installation_id=$1`, f.InstallationID)
		w.exec(`UPDATE installations SET status=$2 WHERE id=$1`, f.InstallationID, repository.InstallationNitradoConnected)
	}
	w.exec(`UPDATE installation_setup_progress SET channels_completed=TRUE, validation_completed=TRUE, current_step='COMPLETE' WHERE installation_id=$1`, w.a2.InstallationID)
	w.exec(`UPDATE installations SET status=$2 WHERE id=$1`, w.a2.InstallationID, repository.InstallationReady)

	w.actors["owner"] = w.a1.OwnerDiscordID
	w.actors["ownerC"] = w.c.OwnerDiscordID
	for _, name := range []string{"administrator", "moderator", "gatekeeper", "player", "adminA2", "orgAdmin", "orgMember"} {
		w.user(name)
	}
	w.giveRole("administrator", w.a1, "ADMINISTRATOR")
	w.giveRole("moderator", w.a1, "MODERATOR")
	w.giveRole("gatekeeper", w.a1, "GATEKEEPER")
	w.giveRole("adminA2", w.a2, "ADMINISTRATOR")
	for name, role := range map[string]string{"orgAdmin": "ADMIN", "orgMember": "MEMBER"} {
		w.exec(`INSERT INTO organization_members(organization_id, user_id, role) VALUES($1,$2,$3)`, w.a1.OrgID, mustAppUserID(t, a, w.actors[name]), role)
	}
	t.Cleanup(w.cleanup)
	return w
}

// cleanup removes what this test stored, as far as the foreign keys allow in this order. It never
// touches a row of another test: every statement is scoped to this world's ids.
func (w *l05World) cleanup() {
	ctx := context.Background()
	g1, _ := w.guildAndServer(w.a1)
	g2, _ := w.guildAndServer(w.c)
	insts := []int64{w.a1.InstallationID, w.a2.InstallationID, w.c.InstallationID}
	orgs := []int64{w.a1.OrgID, w.c.OrgID}
	guilds := []int64{g1, g2}
	for _, q := range []struct {
		sql string
		arg any
	}{
		{`DELETE FROM admin_audit_log WHERE organization_id = ANY($1)`, orgs},
		{`DELETE FROM installation_zones WHERE installation_id = ANY($1)`, insts},
		{`DELETE FROM installation_channel_routes WHERE installation_id = ANY($1)`, insts},
		{`DELETE FROM installation_role_permissions WHERE installation_id = ANY($1)`, insts},
		{`DELETE FROM kills WHERE guild_id = ANY($1)`, guilds},
		{`DELETE FROM player_links WHERE guild_id = ANY($1)`, guilds},
		{`DELETE FROM players WHERE guild_id = ANY($1)`, guilds},
		{`DELETE FROM installations WHERE id = ANY($1)`, insts},
		{`DELETE FROM game_servers WHERE guild_id = ANY($1)`, guilds},
		{`DELETE FROM discord_guild_connections WHERE guild_id = ANY($1)`, guilds},
		{`DELETE FROM organizations WHERE id = ANY($1)`, orgs},
		{`DELETE FROM guilds WHERE id = ANY($1)`, guilds},
	} {
		if _, err := w.a.DB.Pool.Exec(ctx, q.sql, q.arg); err != nil {
			w.t.Logf("cleanup: %s: %v", q.sql, err)
		}
	}
	ids := make([]string, 0, len(w.actors))
	for _, id := range w.actors {
		if id != "" {
			ids = append(ids, id)
		}
	}
	if _, err := w.a.DB.Pool.Exec(ctx, `DELETE FROM app_users WHERE discord_user_id = ANY($1)`, ids); err != nil {
		w.t.Logf("cleanup: app_users: %v", err)
	}
}

// --- what a request left behind ---------------------------------------------------------------

// l05Snapshot is the version of every row a matrix request could write. xmin changes whenever a
// row is written, also when it is rewritten with the same values.
type l05Snapshot struct {
	tables map[string]map[string]string // table -> row key -> xmin
	audit  int64                        // newest admin_audit_log id
}

var l05Tables = []struct{ name, sql string }{
	{"zones", `SELECT id::text, xmin::text FROM installation_zones WHERE installation_id = ANY($1)`},
	{"routes", `SELECT id::text, xmin::text FROM installation_channel_routes WHERE installation_id = ANY($1)`},
	{"settings", `SELECT installation_id::text, xmin::text FROM installation_settings WHERE installation_id = ANY($1)`},
	{"progress", `SELECT installation_id::text, xmin::text FROM installation_setup_progress WHERE installation_id = ANY($1)`},
	{"installations", `SELECT id::text, xmin::text FROM installations WHERE id = ANY($1)`},
	{"links", `SELECT id::text, xmin::text FROM player_links WHERE guild_id IN (SELECT c.guild_id FROM installations i JOIN discord_guild_connections c ON c.id=i.discord_guild_connection_id WHERE i.id = ANY($1))`},
	{"kills", `SELECT id::text, xmin::text FROM kills WHERE guild_id IN (SELECT c.guild_id FROM installations i JOIN discord_guild_connections c ON c.id=i.discord_guild_connection_id WHERE i.id = ANY($1))`},
}

func (w *l05World) snapshot() l05Snapshot {
	w.t.Helper()
	ctx := context.Background()
	insts := []int64{w.a1.InstallationID, w.a2.InstallationID, w.c.InstallationID}
	s := l05Snapshot{tables: map[string]map[string]string{}}
	for _, tb := range l05Tables {
		rows, err := w.a.DB.Pool.Query(ctx, tb.sql, insts)
		if err != nil {
			w.t.Fatal(err)
		}
		m := map[string]string{}
		for rows.Next() {
			var k, x string
			if err := rows.Scan(&k, &x); err != nil {
				w.t.Fatal(err)
			}
			m[k] = x
		}
		rows.Close()
		s.tables[tb.name] = m
	}
	s.audit = w.int64(`SELECT COALESCE(MAX(id),0) FROM admin_audit_log WHERE organization_id = ANY($1)`, []int64{w.a1.OrgID, w.c.OrgID})
	return s
}

// writesSince names every table with rows added, removed or rewritten since before, with the
// number of such rows; "0" when nothing was written.
func (w *l05World) writesSince(before l05Snapshot) string {
	after := w.snapshot()
	var parts []string
	for _, tb := range l05Tables {
		b, a := before.tables[tb.name], after.tables[tb.name]
		n := 0
		for k, x := range a {
			if old, ok := b[k]; !ok || old != x {
				n++
			}
		}
		for k := range b {
			if _, ok := a[k]; !ok {
				n++
			}
		}
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%s:%d", tb.name, n))
		}
	}
	if len(parts) == 0 {
		return "0"
	}
	return strings.Join(parts, " ")
}

// auditSince lists the audit actions recorded since before as "ACTION@installation by actor".
func (w *l05World) auditSince(before l05Snapshot) string {
	w.t.Helper()
	rows, err := w.a.DB.Pool.Query(context.Background(), `SELECT action, COALESCE(installation_id,0), actor_discord_id, result FROM admin_audit_log WHERE organization_id = ANY($1) AND id > $2 ORDER BY id`,
		[]int64{w.a1.OrgID, w.c.OrgID}, before.audit)
	if err != nil {
		w.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var action, actor, result string
		var inst int64
		if err := rows.Scan(&action, &inst, &actor, &result); err != nil {
			w.t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s@%s by %s (%s)", action, w.instName(inst), w.actorName(actor), result))
	}
	if len(out) == 0 {
		return "0"
	}
	return strings.Join(out, "; ")
}

func (w *l05World) instName(id int64) string {
	switch id {
	case w.a1.InstallationID:
		return "a1"
	case w.a2.InstallationID:
		return "a2"
	case w.c.InstallationID:
		return "c"
	}
	return "?"
}

func (w *l05World) actorName(discordID string) string {
	for name, id := range w.actors {
		if id == discordID && id != "" {
			return name
		}
	}
	return "?"
}

// l05Shape is the response without its values: a refusal's code and message, else the sorted keys.
func l05Shape(rr *httptest.ResponseRecorder) (code, shape string) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(rr.Body.Bytes(), &obj); err != nil {
		return "-", "not an object"
	}
	if raw, ok := obj["error"]; ok && len(obj) == 1 {
		var e struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &e)
		return e.Code, "error: " + e.Message
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return "-", "{" + strings.Join(keys, ",") + "}"
}

// req is one matrix request. org/inst are the PATH ids (which may disagree on purpose).
type l05Req struct {
	handler http.HandlerFunc
	method  string
	actor   string
	org     int64
	inst    int64
	extra   map[string]string
	body    any
}

func (w *l05World) send(q l05Req) *httptest.ResponseRecorder {
	w.t.Helper()
	id, known := w.actors[q.actor]
	if !known {
		w.t.Fatalf("unknown actor %q", q.actor)
	}
	req := saasRequest(q.method, "/l05", q.body)
	if id != "" {
		req = withActingUser(req, id)
	}
	pv := map[string]string{"organizationID": strconv.FormatInt(q.org, 10), "installationID": strconv.FormatInt(q.inst, 10)}
	for k, v := range q.extra {
		pv[k] = v
	}
	rr := httptest.NewRecorder()
	q.handler(rr, withPathValues(req, pv))
	return rr
}

// record sends q and adds its row to the matrix.
func (w *l05World) record(group, endpoint, name string, q l05Req) *httptest.ResponseRecorder {
	w.t.Helper()
	before := w.snapshot()
	rr := w.send(q)
	code, shape := l05Shape(rr)
	row := strings.Join([]string{group, endpoint, name, q.actor, strconv.Itoa(rr.Code), code, shape, w.auditSince(before), w.writesSince(before)}, " | ")
	w.rows = append(w.rows, row)
	return rr
}

// --- the three groups ---------------------------------------------------------------------------

func (w *l05World) seedZone(f installationFixture, zoneType string) int64 {
	w.t.Helper()
	guild, server := w.guildAndServer(f)
	z, err := w.a.Zones.CreateZone(context.Background(), f.InstallationID, guild, server, "seed "+zoneType, zoneType, 0, 0, 100, nil, 300, mustAppUserID(w.t, w.a, f.OwnerDiscordID))
	if err != nil {
		w.t.Fatal(err)
	}
	return z.ID
}

func (w *l05World) zoneRequests(f installationFixture) (create func(actor, zoneType string, alert *string) l05Req, update func(actor string, zone int64, body map[string]any) l05Req, del func(actor string, zone int64) l05Req) {
	create = func(actor, zoneType string, alert *string) l05Req {
		return l05Req{handler: w.a.handleCreateZone, method: http.MethodPost, actor: actor, org: f.OrgID, inst: f.InstallationID,
			body: createZoneRequest{Name: "matrix", ZoneType: zoneType, Radius: 50, AlertChannelID: alert}}
	}
	update = func(actor string, zone int64, body map[string]any) l05Req {
		return l05Req{handler: w.a.handleUpdateZone, method: http.MethodPut, actor: actor, org: f.OrgID, inst: f.InstallationID,
			extra: map[string]string{"zoneID": strconv.FormatInt(zone, 10)}, body: body}
	}
	del = func(actor string, zone int64) l05Req {
		return l05Req{handler: w.a.handleDeleteZone, method: http.MethodDelete, actor: actor, org: f.OrgID, inst: f.InstallationID,
			extra: map[string]string{"zoneID": strconv.FormatInt(zone, 10)}}
	}
	return
}

func (w *l05World) zoneMatrix() {
	const g = "zones"
	create, update, del := w.zoneRequests(w.a1)
	rename := map[string]any{"name": "renamed"}
	staff := []string{"owner", "administrator", "moderator", "gatekeeper", "player", "ownerC", "adminA2", "anonymous"}

	for _, zoneType := range []string{repository.ZoneTypeSafezone, repository.ZoneTypeUAV, repository.ZoneTypeBaseRadar} {
		for _, actor := range staff {
			w.record(g, "create "+zoneType, "a1", create(actor, zoneType, nil))
		}
	}
	for _, zoneType := range []string{repository.ZoneTypeSafezone, repository.ZoneTypeUAV, repository.ZoneTypeBaseRadar} {
		for _, actor := range staff {
			w.record(g, "update "+zoneType, "a1", update(actor, w.seedZone(w.a1, zoneType), rename))
		}
	}
	for _, zoneType := range []string{repository.ZoneTypeSafezone, repository.ZoneTypeUAV, repository.ZoneTypeBaseRadar} {
		for _, actor := range staff {
			w.record(g, "delete "+zoneType, "a1", del(actor, w.seedZone(w.a1, zoneType)))
		}
	}

	// The second installation of the same Discord server: a role mapped on a1 means nothing on a2.
	create2, update2, del2 := w.zoneRequests(w.a2)
	for _, actor := range []string{"owner", "administrator", "adminA2", "moderator"} {
		w.record(g, "create SAFEZONE", "a2 (same Discord server)", create2(actor, repository.ZoneTypeSafezone, nil))
		w.record(g, "update SAFEZONE", "a2 (same Discord server)", update2(actor, w.seedZone(w.a2, repository.ZoneTypeSafezone), rename))
		w.record(g, "delete UAV", "a2 (same Discord server)", del2(actor, w.seedZone(w.a2, repository.ZoneTypeUAV)))
	}
	// A zone of a1 addressed through a2's path, and the reverse.
	for _, actor := range []string{"owner", "adminA2"} {
		w.record(g, "update SAFEZONE", "zone of a1, path of a2", update2(actor, w.seedZone(w.a1, repository.ZoneTypeSafezone), rename))
		w.record(g, "delete SAFEZONE", "zone of a1, path of a2", del2(actor, w.seedZone(w.a1, repository.ZoneTypeSafezone)))
	}
	w.record(g, "update SAFEZONE", "zone of a2, path of a1", update("administrator", w.seedZone(w.a2, repository.ZoneTypeSafezone), rename))
	w.record(g, "delete SAFEZONE", "zone of the other Discord server, path of a1", del("owner", w.seedZone(w.c, repository.ZoneTypeSafezone)))

	// Path ids that do not belong together.
	mixed := create("owner", repository.ZoneTypeSafezone, nil)
	mixed.inst = w.c.InstallationID
	w.record(g, "create SAFEZONE", "path: organization A + installation c", mixed)
	mixed = create("ownerC", repository.ZoneTypeSafezone, nil)
	mixed.org = w.c.OrgID
	w.record(g, "create SAFEZONE", "path: organization C + installation a1", mixed)
	createC, _, _ := w.zoneRequests(w.c)
	w.record(g, "create UAV", "c (own installation)", createC("ownerC", repository.ZoneTypeUAV, nil))
	w.record(g, "create UAV", "c", createC("owner", repository.ZoneTypeUAV, nil))
	w.record(g, "create UAV", "c", createC("administrator", repository.ZoneTypeUAV, nil))

	// Stale submissions.
	gone := w.seedZone(w.a1, repository.ZoneTypeSafezone)
	w.send(del("owner", gone))
	for _, actor := range []string{"owner", "moderator", "player"} {
		w.record(g, "update SAFEZONE", "zone already deleted", update(actor, gone, rename))
		w.record(g, "delete SAFEZONE", "zone already deleted", del(actor, gone))
	}
	uav := w.seedZone(w.a1, repository.ZoneTypeUAV)
	rr := w.record(g, "update UAV", "body asks for zoneType SAFEZONE", update("owner", uav, map[string]any{"name": "still uav", "zoneType": repository.ZoneTypeSafezone}))
	if z := decodeBody[zoneDTO](w.t, rr); z.ZoneType != repository.ZoneTypeUAV {
		w.t.Fatalf("a zone's type changed through an update: %q", z.ZoneType)
	}
	bad := create("moderator", repository.ZoneTypeSafezone, nil)
	bad.body = createZoneRequest{Name: "matrix", ZoneType: repository.ZoneTypeSafezone, Radius: 0}
	w.record(g, "create SAFEZONE", "invalid body (radius 0)", bad)
	bad.actor = "player"
	w.record(g, "create SAFEZONE", "invalid body (radius 0)", bad)

	// The alert destination must be a channel of the installation's own Discord server.
	own, foreign, removed := "l05-g1-alerts", "l05-g2-alerts", "l05-g1-removed"
	seedGuildChannels(w.v, w.a1.DiscordGuildID, fakeGuildChannel{ID: own, Name: "alerts", Type: discordgo.ChannelTypeGuildText})
	seedGuildChannels(w.v, w.c.DiscordGuildID, fakeGuildChannel{ID: foreign, Name: "alerts", Type: discordgo.ChannelTypeGuildText})
	w.record(g, "create SAFEZONE", "alert channel of the own Discord server", create("administrator", repository.ZoneTypeSafezone, &own))
	w.record(g, "create SAFEZONE", "alert channel of the other Discord server", create("administrator", repository.ZoneTypeSafezone, &foreign))
	w.record(g, "create SAFEZONE", "alert channel that no longer exists", create("administrator", repository.ZoneTypeSafezone, &removed))
	w.record(g, "create SAFEZONE", "alert channel of the other Discord server", create("moderator", repository.ZoneTypeSafezone, &foreign))
	w.record(g, "update SAFEZONE", "alert channel of the other Discord server", update("owner", w.seedZone(w.a1, repository.ZoneTypeSafezone), map[string]any{"alertChannelId": foreign}))
	w.record(g, "update SAFEZONE", "alert channel of the own Discord server", update("owner", w.seedZone(w.a1, repository.ZoneTypeSafezone), map[string]any{"alertChannelId": own}))

	// Permission taken away between two requests.
	adminRole := fmt.Sprintf("l05-role-administrator-%d", w.a1.InstallationID)
	w.exec(`UPDATE installation_role_permissions SET permission_level='MODERATOR' WHERE installation_id=$1 AND discord_role_id=$2`, w.a1.InstallationID, adminRole)
	w.record(g, "create UAV", "role mapping lowered to MODERATOR", create("administrator", repository.ZoneTypeUAV, nil))
	w.record(g, "delete SAFEZONE", "role mapping lowered to MODERATOR", del("administrator", w.seedZone(w.a1, repository.ZoneTypeSafezone)))
	w.exec(`DELETE FROM installation_role_permissions WHERE installation_id=$1 AND discord_role_id=$2`, w.a1.InstallationID, adminRole)
	w.record(g, "create SAFEZONE", "role mapping deleted", create("administrator", repository.ZoneTypeSafezone, nil))
	if _, err := w.a.Permissions.Set(context.Background(), w.a1.InstallationID, adminRole, "ADMINISTRATOR", mustAppUserID(w.t, w.a, w.a1.OwnerDiscordID)); err != nil {
		w.t.Fatal(err)
	}
	w.forgetRoles()
	w.record(g, "create SAFEZONE", "role mapping restored", create("administrator", repository.ZoneTypeSafezone, nil)) // reads and caches the Discord roles
	held := w.v.memberRoles[w.a1.DiscordGuildID][w.actors["administrator"]]
	w.v.memberRoles[w.a1.DiscordGuildID][w.actors["administrator"]] = nil
	w.record(g, "create SAFEZONE", "Discord role removed, roles read less than 15 s ago", create("administrator", repository.ZoneTypeSafezone, nil))
	w.forgetRoles()
	w.record(g, "create SAFEZONE", "Discord role removed, roles read again", create("administrator", repository.ZoneTypeSafezone, nil))
	w.record(g, "delete UAV", "Discord role removed, roles read again", del("administrator", w.seedZone(w.a1, repository.ZoneTypeUAV)))
	w.v.memberRoles[w.a1.DiscordGuildID][w.actors["administrator"]] = held
	w.forgetRoles()
}

func (w *l05World) linkedPlayer(actor string, f installationFixture) int64 {
	w.t.Helper()
	guild, _ := w.guildAndServer(f)
	player := w.int64(`INSERT INTO players(guild_id, dayz_player_id, display_name) VALUES($1,$2,$3) RETURNING id`, guild, fmt.Sprintf("l05-%s-%d", actor, time.Now().UnixNano()), actor)
	w.exec(`INSERT INTO player_links(guild_id, player_id, discord_user_id, status) VALUES($1,$2,$3,'VERIFIED')`, guild, player, w.actors[actor])
	return player
}

func (w *l05World) kill(f installationFixture, killer int64) {
	w.t.Helper()
	guild, server := w.guildAndServer(f)
	victim := w.int64(`INSERT INTO players(guild_id, dayz_player_id, display_name) VALUES($1,$2,'victim') RETURNING id`, guild, fmt.Sprintf("l05-victim-%d", time.Now().UnixNano()))
	w.exec(`INSERT INTO kills(guild_id, server_id, session_id, event_fingerprint, killer_player_id, victim_player_id, headshot, distance, weapon_display, event_time) VALUES($1,$2,'s',$3,$4,$5,false,80,'M4-A1',$6)`,
		guild, server, fmt.Sprintf("l05-kill-%d", time.Now().UnixNano()), killer, victim, time.Now().UTC().Add(-time.Minute))
}

func (w *l05World) playerMatrix() {
	const g = "player"
	// seen: verified link in the first Discord server, a kill on a1's server only.
	// linkedOnly: verified link in the first Discord server, never seen on any server.
	// seenC: verified link in the other Discord server, a kill on c's server.
	for _, name := range []string{"seen", "linkedOnly", "seenC"} {
		w.user(name)
	}
	seen := w.linkedPlayer("seen", w.a1)
	w.linkedPlayer("linkedOnly", w.a1)
	w.kill(w.a1, seen)
	w.kill(w.c, w.linkedPlayer("seenC", w.c))

	endpoints := []struct {
		name    string
		handler http.HandlerFunc
	}{{"stats", w.a.handlePlayerServerStats}, {"ranked", w.a.handlePlayerServerRanked}}
	ask := func(endpoint int, name, actor string, inst int64) {
		e := endpoints[endpoint]
		w.record(g, e.name, name, l05Req{handler: e.handler, method: http.MethodGet, actor: actor, inst: inst})
	}
	for i := range endpoints {
		for _, actor := range []string{"seen", "linkedOnly", "player", "owner", "administrator", "seenC", "anonymous"} {
			ask(i, "a1", actor, w.a1.InstallationID)
		}
		ask(i, "a2 (same Discord server, never seen there)", "seen", w.a2.InstallationID)
		ask(i, "c (other Discord server)", "seen", w.c.InstallationID)
		ask(i, "c (own link and activity)", "seenC", w.c.InstallationID)
		ask(i, "unknown installation", "seen", 1<<40)
	}
	// Stale: the installation's game server is taken away, then given back.
	_, server := w.guildAndServer(w.a1)
	w.exec(`UPDATE installations SET game_server_id=NULL WHERE id=$1`, w.a1.InstallationID)
	for i := range endpoints {
		ask(i, "a1 after its game server was removed", "seen", w.a1.InstallationID)
	}
	w.exec(`UPDATE installations SET game_server_id=$1 WHERE id=$2`, server, w.a1.InstallationID)
	// Seen on the second server later: that server opens, nothing else changes.
	w.kill(w.a2, seen)
	for i := range endpoints {
		ask(i, "a2 after a kill there", "seen", w.a2.InstallationID)
	}
	// The link stops being verified between two requests.
	guild, _ := w.guildAndServer(w.a1)
	w.exec(`UPDATE player_links SET status='PENDING' WHERE guild_id=$1 AND discord_user_id=$2`, guild, w.actors["seen"])
	for i := range endpoints {
		ask(i, "a1 after the link stopped being verified", "seen", w.a1.InstallationID)
	}
}

func (w *l05World) channelMatrix() {
	const g = "channels"
	kill1, admin1, kill2, removed := "l05-g1-killfeed", "l05-g1-admin", "l05-g2-killfeed", "l05-g1-gone"
	seedGuildChannels(w.v, w.a1.DiscordGuildID,
		fakeGuildChannel{ID: kill1, Name: "killfeed", Type: discordgo.ChannelTypeGuildText},
		fakeGuildChannel{ID: admin1, Name: "admin", Type: discordgo.ChannelTypeGuildText})
	seedGuildChannels(w.v, w.c.DiscordGuildID, fakeGuildChannel{ID: kill2, Name: "killfeed", Type: discordgo.ChannelTypeGuildText})

	setup := func(actor string, f installationFixture, killfeed, adminLog string) l05Req {
		return l05Req{handler: w.a.handleSaveChannelSettings, method: http.MethodPut, actor: actor, org: f.OrgID, inst: f.InstallationID,
			body: InstallationChannelSettings{KillfeedChannelID: killfeed, AdminLogChannelID: adminLog}}
	}
	routes := func(actor string, f installationFixture, set map[string]string) l05Req {
		return l05Req{handler: w.a.handleSaveChannelRoutes, method: http.MethodPut, actor: actor, org: f.OrgID, inst: f.InstallationID,
			body: saveChannelRoutesRequest{Routes: set}}
	}
	// Both endpoints take the same cases; ask builds the request of either.
	type builder func(actor string, f installationFixture, killfeed, adminLog string) l05Req
	both := []struct {
		name  string
		build builder
	}{
		{"setup (PUT channels)", setup},
		{"route save (PUT channel-routes)", func(actor string, f installationFixture, killfeed, adminLog string) l05Req {
			set := map[string]string{"KILLFEED": killfeed}
			if adminLog != "" {
				set["ADMIN_LOGS"] = adminLog
			}
			return routes(actor, f, set)
		}},
	}
	for _, e := range both {
		for _, actor := range []string{"owner", "orgAdmin", "orgMember", "administrator", "moderator", "gatekeeper", "player", "adminA2", "ownerC", "anonymous"} {
			w.record(g, e.name, "a1, own channels", e.build(actor, w.a1, kill1, admin1))
		}
		for _, actor := range []string{"owner", "orgAdmin", "administrator", "adminA2", "orgMember"} {
			w.record(g, e.name, "a2 (same Discord server), the channels a1 uses", e.build(actor, w.a2, kill1, admin1))
		}
		w.record(g, e.name, "a1, killfeed channel of the other Discord server", e.build("owner", w.a1, kill2, ""))
		w.record(g, e.name, "a1, admin channel of the other Discord server", e.build("administrator", w.a1, kill1, kill2))
		w.record(g, e.name, "a1, channel that does not exist", e.build("owner", w.a1, "l05-nowhere", ""))
		w.record(g, e.name, "a1, killfeed channel of the other Discord server", e.build("orgMember", w.a1, kill2, ""))
		w.record(g, e.name, "c (own installation, own channel)", e.build("ownerC", w.c, kill2, ""))
		w.record(g, e.name, "c, channel of the first Discord server", e.build("ownerC", w.c, kill1, ""))
		mixed := e.build("owner", w.a1, kill1, "")
		mixed.inst = w.c.InstallationID
		w.record(g, e.name, "path: organization A + installation c", mixed)
		mixed = e.build("ownerC", w.a1, kill2, "")
		mixed.org = w.c.OrgID
		w.record(g, e.name, "path: organization C + installation a1", mixed)

		// Stale: a channel deleted in Discord after the page listed it.
		seedGuildChannels(w.v, w.a1.DiscordGuildID, fakeGuildChannel{ID: removed, Name: "old", Type: discordgo.ChannelTypeGuildText})
		_ = w.v.DeleteGuildChannel(removed)
		w.record(g, e.name, "a1, channel deleted after the page loaded", e.build("owner", w.a1, kill1, removed))
		w.record(g, e.name, "a1, killfeed left empty", e.build("owner", w.a1, "", admin1))
		// A READY installation whose killfeed moves to another channel must be verified again.
		w.exec(`UPDATE installations SET status=$2 WHERE id=$1`, w.a2.InstallationID, repository.InstallationReady)
		w.exec(`UPDATE installation_setup_progress SET validation_completed=TRUE WHERE installation_id=$1`, w.a2.InstallationID)
		w.record(g, e.name, "a2 READY, killfeed moved to another own channel", e.build("owner", w.a2, admin1, ""))
		if status := w.status(w.a2); status != repository.InstallationConfiguring {
			w.t.Fatalf("%s: a READY installation whose killfeed channel changed is %s, want CONFIGURING", e.name, status)
		}
		w.record(g, e.name, "a2, killfeed moved back", e.build("owner", w.a2, kill1, ""))
	}
	w.record(g, "route save (PUT channel-routes)", "a1, unknown route key", routes("owner", w.a1, map[string]string{"NOT_A_ROUTE": kill1}))
	w.record(g, "route save (PUT channel-routes)", "a1, unknown route key", routes("player", w.a1, map[string]string{"NOT_A_ROUTE": kill1}))
	w.record(g, "route save (PUT channel-routes)", "a1, remove ADMIN_LOGS", routes("owner", w.a1, map[string]string{"ADMIN_LOGS": ""}))
	w.record(g, "route save (PUT channel-routes)", "a1, remove ADMIN_LOGS again (already gone)", routes("owner", w.a1, map[string]string{"ADMIN_LOGS": ""}))
	w.record(g, "route save (PUT channel-routes)", "a1, no routes in the body", routes("owner", w.a1, nil))

	// Permission taken away between two requests.
	w.exec(`DELETE FROM organization_members WHERE organization_id=$1 AND user_id=$2`, w.a1.OrgID, mustAppUserID(w.t, w.a, w.actors["orgAdmin"]))
	w.forgetRoles()
	w.record(g, "route save (PUT channel-routes)", "a1, staff with the ADMINISTRATOR role (reads and caches the Discord roles)", routes("administrator", w.a1, map[string]string{"KILLFEED": kill1}))
	held := w.v.memberRoles[w.a1.DiscordGuildID][w.actors["administrator"]]
	w.v.memberRoles[w.a1.DiscordGuildID][w.actors["administrator"]] = nil
	for _, e := range both {
		w.record(g, e.name, "a1, organization membership removed", e.build("orgAdmin", w.a1, kill1, admin1))
		w.record(g, e.name, "a1, Discord role removed, roles read less than 15 s ago", e.build("administrator", w.a1, kill1, admin1))
	}
	w.forgetRoles()
	for _, e := range both {
		w.record(g, e.name, "a1, Discord role removed, roles read again", e.build("administrator", w.a1, kill1, admin1))
	}
	w.v.memberRoles[w.a1.DiscordGuildID][w.actors["administrator"]] = held
	w.forgetRoles()
}

func TestL05AuthorizationMatrix(t *testing.T) {
	w := newL05World(t)
	w.zoneMatrix()
	w.playerMatrix()
	w.channelMatrix()

	got := strings.Join(w.rows, "\n")
	if path := os.Getenv("L05_MATRIX_OUT"); path != "" {
		if err := os.WriteFile(path, []byte(got+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want := strings.Split(strings.TrimSpace(strings.ReplaceAll(l05MatrixGolden, "\r\n", "\n")), "\n")
	if len(want) != len(w.rows) {
		t.Errorf("the matrix has %d rows, the recorded one has %d", len(w.rows), len(want))
	}
	for i, row := range w.rows {
		if i >= len(want) {
			t.Errorf("row %d is new:\n  %s", i+1, row)
			continue
		}
		if row != want[i] {
			t.Errorf("row %d changed:\n  recorded: %s\n  now:      %s", i+1, want[i], row)
		}
	}
}
