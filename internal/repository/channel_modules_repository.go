package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yourname/dayz-killfeed/internal/channelmodules"
	"github.com/yourname/dayz-killfeed/internal/entitlements"
)

// ChannelModule is one official channel an installation has switched on or off
// (internal/channelmodules).
type ChannelModule struct {
	Type         string
	Enabled      bool
	PanelVersion int
}

// ModuleTarget is one official channel of one running server, as the panel worker and the button
// handlers need it. ChannelID is "" while no channel is chosen. Allowed is false when the
// organization's plan does not include the feature.
type ModuleTarget struct {
	OrganizationID, InstallationID int64
	GuildRowID, ServerID           int64
	DiscordGuildID                 string
	Type                           channelmodules.ChannelType
	Enabled, Allowed               bool
	ChannelID                      string
	Plan                           string // the organization's plan, for features inside the channel
}

// Live reports whether the channel should show its panel and answer its buttons.
func (t ModuleTarget) Live() bool { return t.Enabled && t.Allowed && t.ChannelID != "" }

type ChannelModuleRepository struct{ pool *pgxpool.Pool }

func NewChannelModuleRepository(pool *pgxpool.Pool) *ChannelModuleRepository {
	return &ChannelModuleRepository{pool: pool}
}

// List returns the installation's modules by type key; the installation must be the
// organization's.
func (r *ChannelModuleRepository) List(ctx context.Context, organizationID, installationID int64) (map[string]ChannelModule, error) {
	rows, err := r.pool.Query(ctx, `SELECT m.channel_type, m.enabled, m.panel_version FROM installation_channel_modules m
JOIN installations i ON i.id=m.installation_id WHERE i.organization_id=$1 AND m.installation_id=$2`, organizationID, installationID)
	if err != nil {
		return nil, fmt.Errorf("list channel modules: %w", err)
	}
	defer rows.Close()
	out := map[string]ChannelModule{}
	for rows.Next() {
		var m ChannelModule
		if err := rows.Scan(&m.Type, &m.Enabled, &m.PanelVersion); err != nil {
			return nil, err
		}
		out[m.Type] = m
	}
	return out, rows.Err()
}

// SetEnabled switches the listed types on or off for the organization's installation.
func (r *ChannelModuleRepository) SetEnabled(ctx context.Context, organizationID, installationID int64, types []string, enabled bool, by string) error {
	if len(types) == 0 {
		return nil
	}
	tag, err := r.pool.Exec(ctx, `INSERT INTO installation_channel_modules(installation_id,channel_type,enabled,updated_by)
SELECT i.id, t, $4, $5 FROM installations i CROSS JOIN unnest($3::text[]) t WHERE i.organization_id=$1 AND i.id=$2
ON CONFLICT (installation_id,channel_type) DO UPDATE SET enabled=EXCLUDED.enabled, updated_by=EXCLUDED.updated_by, updated_at=NOW()`,
		organizationID, installationID, types, enabled, by)
	if err != nil {
		return fmt.Errorf("save channel modules: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

// SetPanelVersion records the panel version now up in Discord.
func (r *ChannelModuleRepository) SetPanelVersion(ctx context.Context, installationID int64, channelType string, version int) error {
	_, err := r.pool.Exec(ctx, `UPDATE installation_channel_modules SET panel_version=$3 WHERE installation_id=$1 AND channel_type=$2 AND panel_version<>$3`, installationID, channelType, version)
	return err
}

// moduleTargetsSQL applies the same structural tenant checks as ChannelRouteRepository.
// ResolveChannel: the server, the connection and the installation must agree.
const moduleTargetsSQL = `
SELECT i.organization_id, i.id, g.id, gs.id, g.discord_guild_id, m.channel_type, m.enabled, COALESCE(cr.channel_id,''), COALESCE(s.plan,'')
FROM installation_channel_modules m
JOIN installations i ON i.id=m.installation_id
JOIN discord_guild_connections c ON c.id=i.discord_guild_connection_id AND c.organization_id=i.organization_id
JOIN guilds g ON g.id=c.guild_id
JOIN game_servers gs ON gs.id=i.game_server_id AND gs.guild_id=c.guild_id AND gs.active AND (gs.organization_id IS NULL OR gs.organization_id=i.organization_id)
JOIN unnest($1::text[],$2::text[]) AS reg(channel_type,route_key) ON reg.channel_type=m.channel_type
LEFT JOIN installation_channel_routes cr ON cr.installation_id=i.id AND cr.route_key=reg.route_key
LEFT JOIN subscriptions s ON s.organization_id=i.organization_id`

func registryPairs() (types, routes []string) {
	for _, t := range channelmodules.Types {
		types, routes = append(types, t.Key), append(routes, t.RouteKey)
	}
	return types, routes
}

func (r *ChannelModuleRepository) targets(ctx context.Context, where string, args ...any) ([]ModuleTarget, error) {
	types, routes := registryPairs()
	rows, err := r.pool.Query(ctx, moduleTargetsSQL+where+` ORDER BY g.id, i.id, m.channel_type`, append([]any{types, routes}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("list module targets: %w", err)
	}
	defer rows.Close()
	var out []ModuleTarget
	for rows.Next() {
		var t ModuleTarget
		var key string
		if err := rows.Scan(&t.OrganizationID, &t.InstallationID, &t.GuildRowID, &t.ServerID, &t.DiscordGuildID, &key, &t.Enabled, &t.ChannelID, &t.Plan); err != nil {
			return nil, err
		}
		ct, ok := channelmodules.ByKey(key)
		if !ok {
			continue
		}
		t.Type = ct
		t.Allowed = entitlements.RouteAllowed(entitlements.ForOrganization(t.OrganizationID, t.Plan), ct.RouteKey)
		out = append(out, t)
	}
	return out, rows.Err()
}

// Targets lists every module row of every active server.
func (r *ChannelModuleRepository) Targets(ctx context.Context) ([]ModuleTarget, error) {
	return r.targets(ctx, "")
}

// GuildTargets lists the module rows of one Discord server's active DayZ servers.
func (r *ChannelModuleRepository) GuildTargets(ctx context.Context, discordGuildID string) ([]ModuleTarget, error) {
	return r.targets(ctx, ` WHERE g.discord_guild_id=$3`, discordGuildID)
}

// ErrLayoutBusy: another setup or repair of the same Discord server is running.
var ErrLayoutBusy = errors.New("another setup or repair is running for this Discord server")

// layoutLockClass is the first key of the advisory lock that lets one setup or repair at a time
// change a Discord server's channels. The second is the guild's row id.
const layoutLockClass = 0x43484d4c // "CHML"

// WithLayoutLock runs fn while holding the guild's layout lock, waiting up to wait for another
// run to finish. The lock belongs to a database session, so it holds across bot processes and is
// gone the moment a process dies.
func (r *ChannelModuleRepository) WithLayoutLock(ctx context.Context, guildRowID int64, wait time.Duration, fn func() error) error {
	conn, err := r.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("layout lock: %w", err)
	}
	defer conn.Release()
	deadline := time.Now().Add(wait)
	for {
		var got bool
		if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1::int,$2::int)`, layoutLockClass, int32(guildRowID)).Scan(&got); err != nil {
			return fmt.Errorf("layout lock: %w", err)
		}
		if got {
			break
		}
		if time.Now().After(deadline) {
			return ErrLayoutBusy
		}
		select {
		case <-ctx.Done():
			return ErrLayoutBusy
		case <-time.After(250 * time.Millisecond):
		}
	}
	defer func() {
		release, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(release, `SELECT pg_advisory_unlock($1::int,$2::int)`, layoutLockClass, int32(guildRowID)); err != nil {
			// A session that cannot say it let go is closed: that releases the lock for certain.
			_ = conn.Conn().Close(release)
		}
	}()
	return fn()
}

// Panels lists the recorded panel messages of a guild's official channels by
// "<panel key>|<channel id>".
func (r *ChannelModuleRepository) Panels(ctx context.Context, guildRowID int64) (map[string]string, error) {
	rows, err := r.pool.Query(ctx, `SELECT route_key,channel_id,message_id FROM guild_route_panels WHERE guild_id=$1 AND route_key LIKE 'MODULE:%'`, guildRowID)
	if err != nil {
		return nil, fmt.Errorf("list module panels: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var key, channel, message string
		if err := rows.Scan(&key, &channel, &message); err != nil {
			return nil, err
		}
		out[key+"|"+channel] = message
	}
	return out, rows.Err()
}
