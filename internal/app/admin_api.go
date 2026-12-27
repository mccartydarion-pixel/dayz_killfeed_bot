// Package app: Champion platform-admin (founder) API.
//
// The one HTTP surface allowed to read across organizations. Reads are GET;
// the Owner Hub controls (admin_api_owner.go) are the only writes, each audited
// to platform_audit_log. It lives under /api/admin (never /api/saas), and every
// route is registered through adminHandle and so wrapped by adminRoute, which runs
// requirePlatformAdmin before the handler can execute and lets only a platform
// owner past anything that is not a read (platform staff are view only).
// See docs/ADMIN_API.md.
package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yourname/dayz-killfeed/internal/adminrepo"
	"github.com/yourname/dayz-killfeed/internal/embedrender"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// adminReader is the cross-tenant read model (implemented by
// *adminrepo.Repository); an interface so handlers are unit-testable.
type adminReader interface {
	Ping(ctx context.Context) error
	Overview(ctx context.Context) (adminrepo.Overview, error)
	ListOrganizations(ctx context.Context, f adminrepo.OrganizationFilter) ([]adminrepo.Organization, int64, error)
	GetOrganization(ctx context.Context, id int64) (*adminrepo.Organization, error)
	ListSubscriptions(ctx context.Context, f adminrepo.SubscriptionFilter) ([]adminrepo.SubscriptionRow, int64, error)
	ListInstallations(ctx context.Context, f adminrepo.InstallationFilter) ([]adminrepo.InstallationSummary, int64, error)
	GetInstallation(ctx context.Context, id int64) (*adminrepo.InstallationDetail, error)
	InstallationHealth(ctx context.Context) (adminrepo.HealthSummary, []adminrepo.HealthInstallation, error)
	ListUsers(ctx context.Context, f adminrepo.UserFilter) ([]adminrepo.UserRow, int64, error)
	GetUser(ctx context.Context, id int64) (*adminrepo.UserRow, error)
	CountUsers(ctx context.Context) (total, banned, active30d int64, err error)
	TableSizes(ctx context.Context, limit int) ([]adminrepo.TableSize, error)
}

// Platform roles (docs/ADMIN_API.md "Roles"). OWNER is a Discord account on
// CHAMPION_ADMIN_DISCORD_IDS: full access. STAFF is an account on the platform_staff list the
// owner manages from the Owner Hub: it may read everything under /api/admin and change nothing.
const (
	adminRoleOwner = "OWNER"
	adminRoleStaff = "STAFF"
)

// adminStaffWriteDenied is what platform staff are told on any /api/admin write.
const adminStaffWriteDenied = "platform staff can view but not change this"

// adminIdentity is the safe identity of an authorized platform admin and its role.
type adminIdentity struct {
	DiscordID string
	Role      string
}

// IsOwner reports whether the identity is a platform owner (the only role that may write).
func (i adminIdentity) IsOwner() bool { return i.Role == adminRoleOwner }

type adminHandler func(w http.ResponseWriter, r *http.Request, admin adminIdentity)

// platformStaffStore is the staff list (implemented by *repository.PlatformOwnerRepository);
// an interface so the role gate is unit-testable.
type platformStaffStore interface {
	ListPlatformStaff(ctx context.Context) ([]repository.PlatformStaffMember, error)
	GetPlatformStaff(ctx context.Context, discordID string) (*repository.PlatformStaffMember, error)
	UpsertPlatformStaff(ctx context.Context, discordID, note, addedBy string) (*repository.PlatformStaffMember, repository.PlatformStaffMember, error)
	RemovePlatformStaff(ctx context.Context, discordID string) (repository.PlatformStaffMember, error)
}

// staffStore returns the staff list, or nil when there is none (no database): then nobody is
// staff.
func (a *App) staffStore() platformStaffStore {
	if a.platformStaff != nil {
		return a.platformStaff
	}
	if a.PlatformOwner != nil {
		return a.PlatformOwner
	}
	return nil
}

// requirePlatformAdmin is the single authentication gate for /api/admin. It
// checks, in order:
//
//  1. the internal service secret (the same WEBSITE_API_SECRET bearer every
//     /api/saas route requires)          -> 401 when missing or wrong;
//  2. an acting Discord user id            -> 401 when absent;
//  3. that id on the CHAMPION_ADMIN_DISCORD_IDS allowlist -> role OWNER;
//  4. otherwise that id on the platform_staff list        -> role STAFF;
//  5. otherwise 403.
//
// The owner check comes first and never touches the database, so an owner can never be
// locked out (or demoted) by the staff list. Organization roles (OWNER/ADMIN/MEMBER) and
// Discord guild permissions are deliberately never consulted: neither makes anyone a
// platform admin, and an empty allowlist with an empty staff list means nobody is (fail
// closed). A staff list that cannot be read also denies. It has already written the response
// when it returns ok=false.
//
// It only says who the caller is. What a role may do is decided by adminRoute.
func (a *App) requirePlatformAdmin(w http.ResponseWriter, r *http.Request) (adminIdentity, bool) {
	if !a.requireSaaSServiceAuth(w, r) {
		return adminIdentity{}, false
	}
	id := strings.TrimSpace(r.Header.Get(actingUserHeader))
	if id == "" {
		writeSaaSError(w, codeUnauthorized, "missing acting user")
		return adminIdentity{}, false
	}
	if a.Config != nil && a.Config.IsPlatformAdmin(id) {
		return adminIdentity{DiscordID: id, Role: adminRoleOwner}, true
	}
	if store := a.staffStore(); store != nil && isDiscordSnowflake(id) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		member, err := store.GetPlatformStaff(ctx, id)
		cancel()
		if err != nil {
			slog.Error("component=admin_api", "event", "admin_staff_lookup_failed", "route", adminRouteLabel(r), "err", err.Error())
			writeSaaSError(w, codeInternalError, "could not verify platform access")
			return adminIdentity{}, false
		}
		if member != nil {
			return adminIdentity{DiscordID: id, Role: adminRoleStaff}, true
		}
	}
	slog.Warn("component=admin_api", "event", "admin_denied", "acting_admin_discord_id", clipForLog(id, 40), "route", adminRouteLabel(r))
	writeSaaSError(w, codeForbidden, "platform admin access required")
	return adminIdentity{}, false
}

// adminRequestIsRead reports whether the request is a read. Under /api/admin a read is a GET
// (or the HEAD the mux answers for a GET pattern) and nothing else: no GET route changes
// anything or returns a secret, and adminHandle refuses to register one that says it does.
func adminRequestIsRead(r *http.Request) bool {
	return r.Method == http.MethodGet || r.Method == http.MethodHead
}

// adminRoute wraps a handler so it cannot run without requirePlatformAdmin, so that only a
// platform owner can reach anything that is not a read, and so every admin request is logged
// (event, admin, role, route, tenant ids - never headers, query text or response bodies).
//
// The staff rule lives here and only here: a handler never has to remember it, and a new
// write route is owner-only the moment it is registered.
func (a *App) adminRoute(h adminHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("component=admin_api", "event", "admin_panic", "route", adminRouteLabel(r), "panic", fmt.Sprint(rec))
				writeSaaSError(w, codeInternalError, "internal error")
			}
		}()
		admin, ok := a.requirePlatformAdmin(w, r)
		if !ok {
			return
		}
		read := adminRequestIsRead(r)
		if !read && !admin.IsOwner() {
			slog.Warn("component=admin_api", "event", "admin_write_denied", "acting_admin_discord_id", admin.DiscordID, "role", admin.Role, "route", adminRouteLabel(r))
			writeSaaSError(w, codeForbidden, adminStaffWriteDenied)
			return
		}
		if a.adminSaaS == nil {
			writeSaaSError(w, codeInternalError, "admin data source unavailable")
			return
		}
		event := "admin_read"
		if !read {
			event = "admin_write"
		}
		attrs := []any{"event", event, "acting_admin_discord_id", admin.DiscordID, "role", admin.Role, "route", adminRouteLabel(r)}
		if v := r.PathValue("organizationID"); v != "" {
			attrs = append(attrs, "organization_id", clipForLog(v, 20))
		}
		if v := r.PathValue("installationID"); v != "" {
			attrs = append(attrs, "installation_id", clipForLog(v, 20))
		}
		slog.Info("component=admin_api", attrs...)
		h(w, r, admin)
	}
}

// adminHandle is the ONLY way a route gets onto /api/admin: it wraps the handler in adminRoute
// and records the pattern, so the role rule cannot be skipped and the registered routes can be
// listed (the tests walk them and prove every non-GET one refuses platform staff). The pattern
// must be "METHOD /api/admin/...".
func (a *App) adminHandle(pattern string, h adminHandler) {
	method, path, ok := strings.Cut(pattern, " ")
	if !ok || method == "" || !strings.HasPrefix(path, "/api/admin/") {
		panic("adminHandle: pattern must be \"METHOD /api/admin/...\", got " + strconv.Quote(pattern))
	}
	a.adminRoutes = append(a.adminRoutes, pattern)
	if a.HTTPServer != nil {
		a.HTTPServer.Handle(pattern, a.adminRoute(h))
	}
}

func adminRouteLabel(r *http.Request) string {
	if r.Pattern != "" {
		return r.Pattern
	}
	return r.Method + " " + r.URL.Path
}

func clipForLog(s string, n int) string {
	if len(s) > n {
		s = s[:n]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

// --- response writing + secret guard ----------------------------------------------------------

// adminSecretValues are configured secrets that must never appear in an admin
// response. Every DTO is built from explicit non-secret columns, so this is a
// backstop, not the primary protection: should a secret ever reach a body (say a
// customer stored one in a guild name), the response is withheld instead of sent.
func (a *App) adminSecretValues() []string {
	var vals []string
	add := func(v string) {
		if v = strings.TrimSpace(v); len(v) >= 8 {
			vals = append(vals, v)
		}
	}
	if a.Config != nil {
		add(a.Config.WebsiteAPISecret)
		add(a.Config.DiscordToken)
		add(a.Config.NitradoToken)
		add(a.Config.CredentialEncryptionKey)
		add(a.Config.DatabaseURL)
		if u, err := url.Parse(a.Config.DatabaseURL); err == nil && u.User != nil {
			if pw, ok := u.User.Password(); ok {
				add(pw)
			}
		}
	}
	for _, name := range []string{"CHAMPION_SAAS_API_SECRET", "DISCORD_CLIENT_SECRET", "RAILWAY_TOKEN", "DATABASE_URL"} {
		add(os.Getenv(name))
	}
	return vals
}

func (a *App) writeAdminJSON(w http.ResponseWriter, status int, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		slog.Error("component=admin_api", "event", "admin_marshal_failed", "err", err.Error())
		writeSaaSError(w, codeInternalError, "internal error")
		return
	}
	for _, secret := range a.adminSecretValues() {
		if bytes.Contains(body, []byte(secret)) {
			slog.Error("component=admin_api", "event", "admin_response_withheld", "reason", "configured secret present in response body")
			writeSaaSError(w, codeInternalError, "response withheld")
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// --- list parameters ----------------------------------------------------------------------------

type adminListParams struct {
	Limit  int
	Cursor int64
	Search string
	Query  url.Values
}

const adminCursorPrefix = "adm1:"

func encodeAdminCursor(id int64) *string {
	if id <= 0 {
		return nil
	}
	s := base64.RawURLEncoding.EncodeToString([]byte(adminCursorPrefix + strconv.FormatInt(id, 10)))
	return &s
}

func decodeAdminCursor(s string) (int64, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || !strings.HasPrefix(string(raw), adminCursorPrefix) {
		return 0, false
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(string(raw), adminCursorPrefix), 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// parseAdminListParams validates limit/cursor/search. limit defaults to 50; 0 or
// a negative or non-numeric limit is rejected (never "unlimited"); anything above
// 100 is clamped to 100.
func parseAdminListParams(w http.ResponseWriter, r *http.Request) (adminListParams, bool) {
	q := r.URL.Query()
	p := adminListParams{Limit: adminrepo.DefaultLimit, Query: q}
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			writeSaaSError(w, codeInvalidRequest, "limit must be a positive integer (max 100)")
			return p, false
		}
		if n > adminrepo.MaxLimit {
			n = adminrepo.MaxLimit
		}
		p.Limit = n
	}
	if raw := strings.TrimSpace(q.Get("cursor")); raw != "" {
		id, ok := decodeAdminCursor(raw)
		if !ok {
			writeSaaSError(w, codeInvalidRequest, "invalid cursor")
			return p, false
		}
		p.Cursor = id
	}
	if raw := strings.TrimSpace(q.Get("search")); raw != "" {
		if utf8.RuneCountInString(raw) > adminrepo.MaxSearchLen {
			writeSaaSError(w, codeInvalidRequest, "search is too long")
			return p, false
		}
		p.Search = raw
	}
	return p, true
}

// adminEnumParam reads an optional filter validated against the real vocabulary
// (case-insensitive). An unknown value is not an error: no row can have it, so the
// caller answers with an empty page (and never queries) - which keeps a typo in a
// free-text filter box from breaking the whole page.
func adminEnumParam(q url.Values, name string, known func(string) bool) (value string, unknown bool) {
	v := strings.ToUpper(strings.TrimSpace(q.Get(name)))
	if v == "" {
		return "", false
	}
	if !known(v) {
		return "", true
	}
	return v, false
}

// adminPlanParam accepts a plan name: short, letters/digits/underscore/hyphen only.
// Anything else cannot match a plan, so it too means "no rows".
func adminPlanParam(q url.Values) (value string, unknown bool) {
	v := strings.TrimSpace(q.Get("plan"))
	if v == "" {
		return "", false
	}
	if len(v) > 40 {
		return "", true
	}
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return "", true
		}
	}
	return v, false
}

type adminListResponse[T any] struct {
	Items      []T     `json:"items"`
	NextCursor *string `json:"nextCursor"`
	Limit      int     `json:"limit"`
}

func adminList[T any](items []T, next int64, limit int) adminListResponse[T] {
	if items == nil {
		items = []T{}
	}
	return adminListResponse[T]{Items: items, NextCursor: encodeAdminCursor(next), Limit: limit}
}

func (a *App) adminReadFailed(w http.ResponseWriter, what string, err error) {
	// The raw error can carry SQL detail; log it, send a fixed message.
	slog.Warn("component=admin_api", "event", "admin_read_failed", "what", what, "err", err.Error())
	writeSaaSError(w, codeInternalError, "could not load "+what)
}

// --- handlers --------------------------------------------------------------------------------------

func (a *App) handleAdminOverview(w http.ResponseWriter, r *http.Request, _ adminIdentity) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	out, err := a.adminSaaS.Overview(ctx)
	if err != nil {
		a.adminReadFailed(w, "overview", err)
		return
	}
	out.BackendStatus = a.backendStatus()
	a.writeAdminJSON(w, http.StatusOK, out)
}

func (a *App) handleAdminListOrganizations(w http.ResponseWriter, r *http.Request, _ adminIdentity) {
	p, ok := parseAdminListParams(w, r)
	if !ok {
		return
	}
	f := adminrepo.OrganizationFilter{Limit: p.Limit, Cursor: p.Cursor, Search: p.Search}
	var unknownSub, unknownInst, unknownPlan bool
	f.SubscriptionStatus, unknownSub = adminEnumParam(p.Query, "subscriptionStatus", adminrepo.IsSubscriptionStatus)
	// The website's customer filter sends `status` meaning the installation status.
	instParam := "installationStatus"
	if p.Query.Get(instParam) == "" {
		instParam = "status"
	}
	f.InstallationStatus, unknownInst = adminEnumParam(p.Query, instParam, adminrepo.IsInstallationStatus)
	f.Plan, unknownPlan = adminPlanParam(p.Query)
	// noServer=true: only organizations with no game server connected (the accidental ones).
	f.NoServer = strings.EqualFold(strings.TrimSpace(p.Query.Get("noServer")), "true")
	if unknownSub || unknownInst || unknownPlan {
		a.writeAdminJSON(w, http.StatusOK, adminList([]adminrepo.Organization{}, 0, p.Limit))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	rows, next, err := a.adminSaaS.ListOrganizations(ctx, f)
	if err != nil {
		a.adminReadFailed(w, "organizations", err)
		return
	}
	a.writeAdminJSON(w, http.StatusOK, adminList(rows, next, p.Limit))
}

func (a *App) handleAdminGetOrganization(w http.ResponseWriter, r *http.Request, _ adminIdentity) {
	id, ok := pathInt64(w, r, "organizationID")
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	d, err := a.adminSaaS.GetOrganization(ctx, id)
	if err != nil {
		a.adminReadFailed(w, "organization", err)
		return
	}
	if d == nil {
		writeSaaSError(w, codeNotFound, "organization not found")
		return
	}
	detail := adminOrganizationDetailDTO{Organization: d, RecentPayments: []adminBillingTransactionDTO{}}
	if a.SaaSSubscriptions != nil {
		rows, _, err := a.SaaSSubscriptions.ListBillingTransactions(ctx, repository.BillingTransactionFilter{OrganizationID: id, Limit: adminRecentPaymentsLimit})
		if err != nil {
			a.adminReadFailed(w, "organization recent payments", err)
			return
		}
		for _, row := range rows {
			detail.RecentPayments = append(detail.RecentPayments, adminBillingPaymentDTO(row))
		}
	}
	a.writeAdminJSON(w, http.StatusOK, detail)
}

func (a *App) handleAdminListSubscriptions(w http.ResponseWriter, r *http.Request, _ adminIdentity) {
	p, ok := parseAdminListParams(w, r)
	if !ok {
		return
	}
	f := adminrepo.SubscriptionFilter{Limit: p.Limit, Cursor: p.Cursor, Search: p.Search}
	var unknownStatus, unknownPlan bool
	f.Status, unknownStatus = adminEnumParam(p.Query, "status", adminrepo.IsSubscriptionStatus)
	f.Plan, unknownPlan = adminPlanParam(p.Query)
	if unknownStatus || unknownPlan {
		a.writeAdminJSON(w, http.StatusOK, adminList([]adminrepo.SubscriptionRow{}, 0, p.Limit))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	rows, next, err := a.adminSaaS.ListSubscriptions(ctx, f)
	if err != nil {
		a.adminReadFailed(w, "subscriptions", err)
		return
	}
	a.writeAdminJSON(w, http.StatusOK, adminList(rows, next, p.Limit))
}

func (a *App) handleAdminListInstallations(w http.ResponseWriter, r *http.Request, _ adminIdentity) {
	p, ok := parseAdminListParams(w, r)
	if !ok {
		return
	}
	f := adminrepo.InstallationFilter{Limit: p.Limit, Cursor: p.Cursor, Search: p.Search}
	var unknownStatus, unknownHealth bool
	f.Status, unknownStatus = adminEnumParam(p.Query, "status", adminrepo.IsInstallationStatus)
	f.Health, unknownHealth = adminEnumParam(p.Query, "health", adminrepo.IsHealth)
	if raw := strings.TrimSpace(p.Query.Get("organizationId")); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			writeSaaSError(w, codeInvalidRequest, "invalid organizationId")
			return
		}
		f.OrganizationID = id
	}
	if unknownStatus || unknownHealth {
		a.writeAdminJSON(w, http.StatusOK, adminList([]adminrepo.InstallationSummary{}, 0, p.Limit))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	rows, next, err := a.adminSaaS.ListInstallations(ctx, f)
	if err != nil {
		a.adminReadFailed(w, "installations", err)
		return
	}
	a.writeAdminJSON(w, http.StatusOK, adminList(rows, next, p.Limit))
}

func (a *App) handleAdminGetInstallation(w http.ResponseWriter, r *http.Request, _ adminIdentity) {
	id, ok := pathInt64(w, r, "installationID")
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	d, err := a.adminSaaS.GetInstallation(ctx, id)
	if err != nil {
		a.adminReadFailed(w, "installation", err)
		return
	}
	if d == nil {
		writeSaaSError(w, codeNotFound, "installation not found")
		return
	}
	// Channel names are not stored; fill them from the Discord cache when the bot
	// already knows the channel (no live Discord call, never per-row lookups).
	for i := range d.ChannelRoutes {
		if name := a.adminChannelName(d.ChannelRoutes[i].ChannelID); name != "" {
			n := name
			d.ChannelRoutes[i].ChannelName = &n
		}
	}
	a.writeAdminJSON(w, http.StatusOK, d)
}

// adminChannelName resolves a channel id from the Discord state cache only.
func (a *App) adminChannelName(channelID string) string {
	if a.adminChannelNames != nil {
		return a.adminChannelNames(channelID)
	}
	if a.Discord == nil {
		return ""
	}
	s := a.Discord.Session()
	if s == nil || s.State == nil {
		return ""
	}
	ch, err := s.State.Channel(channelID)
	if err != nil || ch == nil {
		return ""
	}
	return ch.Name
}

type adminComponent struct {
	Name                string  `json:"name"`
	State               string  `json:"state"`
	Critical            bool    `json:"critical"`
	ConsecutiveFailures int     `json:"consecutiveFailures"`
	LastSuccessAt       *string `json:"lastSuccessAt"`
	LastFailureAt       *string `json:"lastFailureAt"`
}

type adminWorker struct {
	Name            string  `json:"name"`
	State           string  `json:"state"`
	Running         bool    `json:"running"`
	StartedAt       string  `json:"startedAt"`
	LastHeartbeatAt string  `json:"lastHeartbeatAt"`
	LastSuccessAt   *string `json:"lastSuccessAt"`
	LastErrorAt     *string `json:"lastErrorAt"`
}

type adminBackendHealth struct {
	Overall       string           `json:"overall"`
	UptimeSeconds int64            `json:"uptimeSeconds"`
	Components    []adminComponent `json:"components"`
	Workers       []adminWorker    `json:"workers"`
	WorkerTotal   int              `json:"workerTotal"`
	// Episodes are the recorded stretches of a component being DEGRADED or UNHEALTHY since this
	// process started, newest first (at most 64): component, reason, when it was first seen and
	// when it was seen healthy again. Absent on older builds and while there are none.
	Episodes []HealthEpisode `json:"episodes,omitempty"`
}

// adminHealthResponse is the website's AdminHealth (backendStatus + the
// installations needing attention) plus the structured runtime/database/summary.
type adminHealthResponse struct {
	BackendStatus string                         `json:"backendStatus"`
	Installations []adminrepo.HealthInstallation `json:"installations"`
	GeneratedAt   string                         `json:"generatedAt"`
	Backend       adminBackendHealth             `json:"backend"`
	Database      map[string]bool                `json:"database"`
	Discord       map[string]bool                `json:"discord"`
	Summary       adminrepo.HealthSummary        `json:"summary"`
	// EmbedRender: custom embed template rollout state and cumulative counters (no
	// player names, no template contents).
	EmbedRender adminEmbedRender `json:"embedRender"`
	// Performance: DB pool/query and route-cache counters (Champion Performance Phase 1).
	Performance adminPerformance `json:"performance"`
}

type adminEmbedRender struct {
	Enabled bool `json:"enabled"`
	embedrender.Stats
}

// adminPerformance is the internal-only performance snapshot (Champion
// Performance Phase 1, section 35 "observability summary") - never exposed
// on any customer-facing surface, only here behind requirePlatformAdmin. All
// figures are cumulative, in-process counters (reset on restart), not a
// time-windowed rate, so two consecutive reads a known interval apart are
// how an operator derives a rate.
type adminPerformance struct {
	Database adminDatabasePerformance `json:"database"`
	Routing  adminRoutingPerformance  `json:"routing"`
	// TableSizes: the largest tables on disk, biggest first (at most
	// adminrepo.MaxTableSizes), from the catalog only - never a table scan,
	// never row content. Empty when the read fails; the health response
	// itself never fails because of it.
	TableSizes []adminrepo.TableSize `json:"tableSizes"`
}

type adminDatabasePerformance struct {
	PoolTotalConns        int32   `json:"poolTotalConns"`
	PoolIdleConns         int32   `json:"poolIdleConns"`
	PoolMaxConns          int32   `json:"poolMaxConns"`
	PoolAcquiredConns     int32   `json:"poolAcquiredConns"`
	PoolAcquireCount      int64   `json:"poolAcquireCount"`
	PoolEmptyAcquireCount int64   `json:"poolEmptyAcquireCount"` // acquires that had to wait for a free connection
	PoolAcquireDurationMS int64   `json:"poolAcquireDurationMs"` // cumulative time every acquire has spent waiting
	QueryTotal            int64   `json:"queryTotal"`
	QuerySlow             int64   `json:"querySlow"` // at/above SLOW_QUERY_THRESHOLD_MS
	QueryAvgDurationMS    float64 `json:"queryAvgDurationMs"`

	// Phase 2.2, all optional: what a slow statement count alone cannot tell apart. Absent from
	// an older bot; a client must treat a missing field as unknown, not as zero.
	PoolCanceledAcquireCount *int64   `json:"poolCanceledAcquireCount,omitempty"` // acquires given up while waiting
	PoolEmptyAcquireWaitMS   *int64   `json:"poolEmptyAcquireWaitMs,omitempty"`   // cumulative wait of acquires that found no free connection
	AcquireSlow              *int64   `json:"acquireSlow,omitempty"`              // acquires that waited at least the slow threshold
	AcquireMaxMS             *float64 `json:"acquireMaxMs,omitempty"`
	TxTotal                  *int64   `json:"txTotal,omitempty"`
	TxSlow                   *int64   `json:"txSlow,omitempty"` // transactions open at least the slow threshold
	TxMaxMS                  *float64 `json:"txMaxMs,omitempty"`
	TxIdleMS                 *float64 `json:"txIdleMs,omitempty"` // time transactions were open without running a statement
	TxAbandoned              *int64   `json:"txAbandoned,omitempty"`
	TxSlowOverlapping        *int64   `json:"txSlowOverlapping,omitempty"` // slow only because of statements counted in slowQueryCount
	// Lock waits are sampled: a lower bound. lockSampling false means they were not measured, so
	// the two lockWait figures are then absent rather than zero.
	LockSampling       *bool    `json:"lockSampling,omitempty"`
	LockWaitStatements *int64   `json:"lockWaitStatements,omitempty"`
	LockWaitSampledMS  *float64 `json:"lockWaitSampledMs,omitempty"`
	// QueryGroups: the statement groups with the most slow statements (at most
	// adminQueryGroupLimit). SQL shape only, never a value.
	QueryGroups []adminQueryGroup `json:"queryGroups,omitempty"`
}

const adminQueryGroupLimit = 15

// adminStatementText is a statement's text as the admin API may show it. Which statements are listed
// depends on how long they took, so one that names a credential column can be among them at any time;
// its text stays out, op and fingerprint still identify it.
func adminStatementText(sql string) string {
	if strings.Contains(strings.ToLower(sql), "credential_") {
		return "(statement on stored credentials)"
	}
	return sql
}

type adminQueryGroup struct {
	Op                string  `json:"op"`
	Fingerprint       string  `json:"fingerprint"`
	SQL               string  `json:"sql"`
	Count             int64   `json:"count"`
	Slow              int64   `json:"slow"`
	TotalMS           float64 `json:"totalMs"`
	MaxMS             float64 `json:"maxMs"`
	AcquireWaitMS     float64 `json:"acquireWaitMs"`
	LockWaitSampledMS float64 `json:"lockWaitSampledMs"`
}

type adminRoutingPerformance struct {
	CacheHits    int64   `json:"cacheHits"`
	CacheMisses  int64   `json:"cacheMisses"`
	CacheHitRate float64 `json:"cacheHitRate"`
	CacheEntries int     `json:"cacheEntries"`
}

// performanceSnapshot reads the in-process counters this phase added
// (internal/database's query tracer + pgxpool.Stat(), internal/routing's
// resolver hit/miss counters) - never a query of its own, so calling it adds
// no additional database load.
func (a *App) performanceSnapshot() adminPerformance {
	var perf adminPerformance
	if a.DB != nil {
		if ext, ok := a.DB.ExtendedPoolStats(); ok {
			perf.Database.PoolTotalConns, perf.Database.PoolIdleConns, perf.Database.PoolMaxConns = ext.TotalConns, ext.IdleConns, ext.MaxConns
			perf.Database.PoolAcquiredConns = ext.AcquiredConns
			perf.Database.PoolAcquireCount, perf.Database.PoolEmptyAcquireCount = ext.AcquireCount, ext.EmptyAcquireCount
			perf.Database.PoolAcquireDurationMS = ext.AcquireDuration.Milliseconds()
		}
		qs := a.DB.QueryStats()
		perf.Database.QueryTotal, perf.Database.QuerySlow, perf.Database.QueryAvgDurationMS = qs.Total, qs.Slow, qs.AvgDurationMS
		if ext, ok := a.DB.ExtendedPoolStats(); ok {
			canceled, emptyWait := ext.CanceledAcquireCount, ext.EmptyAcquireWaitTime.Milliseconds()
			perf.Database.PoolCanceledAcquireCount, perf.Database.PoolEmptyAcquireWaitMS = &canceled, &emptyWait
			ts := a.DB.TraceStats()
			perf.Database.AcquireSlow, perf.Database.AcquireMaxMS = &ts.AcquireSlow, &ts.AcquireMaxMS
			perf.Database.TxTotal, perf.Database.TxSlow, perf.Database.TxAbandoned = &ts.TxTotal, &ts.TxSlow, &ts.TxAbandoned
			perf.Database.TxSlowOverlapping = &ts.TxSlowOverlapping
			perf.Database.TxMaxMS, perf.Database.TxIdleMS = &ts.TxMaxMS, &ts.TxIdleMS
			perf.Database.LockSampling = &ts.LockSampling
			if ts.LockSampling {
				perf.Database.LockWaitStatements, perf.Database.LockWaitSampledMS = &ts.LockWaitStatements, &ts.LockWaitSampledMS
			}
			for _, g := range a.DB.QueryGroups(adminQueryGroupLimit) {
				perf.Database.QueryGroups = append(perf.Database.QueryGroups, adminQueryGroup{Op: g.Op, Fingerprint: g.Fingerprint, SQL: adminStatementText(g.SQL),
					Count: g.Count, Slow: g.Slow, TotalMS: g.TotalMS, MaxMS: g.MaxMS, AcquireWaitMS: g.AcquireWaitMS, LockWaitSampledMS: g.LockWaitSampledMS})
			}
		}
	}
	if a.ChannelRoutes != nil {
		rs := a.ChannelRoutes.Stats()
		perf.Routing.CacheHits, perf.Routing.CacheMisses, perf.Routing.CacheEntries = rs.Hits, rs.Misses, rs.Entries
		perf.Routing.CacheHitRate = rs.HitRate()
	}
	return perf
}

// backendStatus is the runtime health registry's overall state ("UNKNOWN" when the
// registry is not available). No invented values.
func (a *App) backendStatus() string {
	if a.HealthRegistry == nil {
		return "UNKNOWN"
	}
	return string(a.HealthRegistry.Snapshot().Overall)
}

// handleAdminHealth reports stored/in-memory state only: no live Nitrado call,
// no per-row Discord call, and no invented percentages. Free-text error messages
// from components and workers are intentionally omitted.
func (a *App) handleAdminHealth(w http.ResponseWriter, r *http.Request, _ adminIdentity) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	resp := adminHealthResponse{GeneratedAt: time.Now().UTC().Format(time.RFC3339), BackendStatus: a.backendStatus()}

	resp.Backend = adminBackendHealth{Overall: resp.BackendStatus, Components: []adminComponent{}, Workers: []adminWorker{}}
	if a.HealthRegistry != nil {
		snap := a.HealthRegistry.Snapshot()
		resp.Backend.UptimeSeconds = int64(a.HealthRegistry.Uptime().Seconds())
		resp.Backend.Episodes = a.processHealthEpisodes()
		for _, c := range snap.Components {
			resp.Backend.Components = append(resp.Backend.Components, adminComponent{
				Name: c.Name, State: string(c.State), Critical: c.Critical, ConsecutiveFailures: c.ConsecutiveFailures,
				LastSuccessAt: nullableTimeStr(c.LastSuccessAt), LastFailureAt: nullableTimeStr(c.LastFailureAt),
			})
		}
	}
	if a.Workers != nil {
		workers := a.Workers.Snapshot(30 * time.Second)
		resp.Backend.WorkerTotal = len(workers)
		for i, wk := range workers {
			if i >= 200 {
				break
			}
			resp.Backend.Workers = append(resp.Backend.Workers, adminWorker{
				Name: wk.Name, State: string(wk.State), Running: wk.Running,
				StartedAt: wk.StartedAt.UTC().Format(time.RFC3339), LastHeartbeatAt: wk.LastHeartbeatAt.UTC().Format(time.RFC3339),
				LastSuccessAt: nullableTimeStr(wk.LastSuccessAt), LastErrorAt: nullableTimeStr(wk.LastErrorAt),
			})
		}
	}

	resp.Database = map[string]bool{"ok": a.adminSaaS.Ping(ctx) == nil}
	resp.Discord = map[string]bool{"configured": a.Discord != nil, "ready": false}
	if a.Discord != nil {
		if s := a.Discord.Session(); s != nil {
			resp.Discord["ready"] = s.DataReady
		}
	}

	summary, items, err := a.adminSaaS.InstallationHealth(ctx)
	if err != nil {
		a.adminReadFailed(w, "installation health", err)
		return
	}
	resp.Summary, resp.Installations = summary, items
	resp.EmbedRender = adminEmbedRender{Enabled: a.EmbedRenderer.Enabled(), Stats: a.EmbedRenderer.Stats()}
	resp.Performance = a.performanceSnapshot()
	resp.Performance.TableSizes = []adminrepo.TableSize{}
	if sizes, err := a.adminSaaS.TableSizes(ctx, adminrepo.MaxTableSizes); err != nil {
		slog.Warn("component=admin_api", "event", "table_sizes_failed", "err", err.Error())
	} else if sizes != nil {
		resp.Performance.TableSizes = sizes
	}
	a.writeAdminJSON(w, http.StatusOK, resp)
}

// registerAdminAPI wires /api/admin/... . Reads are GET; the only writes are the
// Owner Hub controls in admin_api_owner.go (Phase 2), each audited.
func (a *App) registerAdminAPI() {
	if a.HTTPServer == nil {
		return
	}
	a.adminHandle("GET /api/admin/overview", a.handleAdminOverview)
	a.adminHandle("GET /api/admin/organizations", a.handleAdminListOrganizations)
	a.adminHandle("GET /api/admin/organizations/{organizationID}", a.handleAdminGetOrganization)
	a.adminHandle("GET /api/admin/subscriptions", a.handleAdminListSubscriptions)
	a.adminHandle("GET /api/admin/installations", a.handleAdminListInstallations)
	a.adminHandle("GET /api/admin/installations/{installationID}", a.handleAdminGetInstallation)
	a.adminHandle("GET /api/admin/health", a.handleAdminHealth)
	a.adminHandle("GET /api/admin/live-sync", a.handleAdminLiveSync)
	a.registerAdminBillingRoutes()
	a.registerOwnerAPI()
	a.registerDeleteAPI()
	a.registerOpsAPI()
	a.registerFlagsAPI()
	a.registerAutopilotAdminAPI()
	a.registerUsersAPI()
	a.registerOwnerOpsAPI()
	a.registerStaffAPI()
}
