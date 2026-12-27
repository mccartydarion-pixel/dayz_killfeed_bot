package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// InfoPanel is one information panel of an installation (docs/INFO_PANELS.md). Content is the
// owner's text as internal/infopanels reads it.
type InfoPanel struct {
	OrganizationID, InstallationID int64
	GuildRowID                     int64
	DiscordGuildID                 string
	Key                            string
	Enabled                        bool
	ChannelID                      string
	Content                        json.RawMessage
}

// PanelKey is the panel's key in guild_route_panels. It names the installation, so two
// installations in one Discord server never share or retire each other's message.
func (p InfoPanel) PanelKey() string { return fmt.Sprintf("INFO:%s:%d", p.Key, p.InstallationID) }

type InfoPanelRepository struct{ pool *pgxpool.Pool }

func NewInfoPanelRepository(pool *pgxpool.Pool) *InfoPanelRepository {
	return &InfoPanelRepository{pool: pool}
}

// The connection must belong to the installation's organization, as everywhere a channel is chosen.
const infoPanelsSQL = `
SELECT i.organization_id, i.id, g.id, g.discord_guild_id, p.panel_key, p.enabled, p.channel_id, p.content
FROM installation_info_panels p
JOIN installations i ON i.id=p.installation_id
JOIN discord_guild_connections c ON c.id=i.discord_guild_connection_id AND c.organization_id=i.organization_id
JOIN guilds g ON g.id=c.guild_id`

func (r *InfoPanelRepository) query(ctx context.Context, where string, args ...any) ([]InfoPanel, error) {
	rows, err := r.pool.Query(ctx, infoPanelsSQL+where+` ORDER BY i.id, p.panel_key`, args...)
	if err != nil {
		return nil, fmt.Errorf("list info panels: %w", err)
	}
	defer rows.Close()
	var out []InfoPanel
	for rows.Next() {
		var p InfoPanel
		if err := rows.Scan(&p.OrganizationID, &p.InstallationID, &p.GuildRowID, &p.DiscordGuildID, &p.Key, &p.Enabled, &p.ChannelID, &p.Content); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// All lists every stored panel, switched off ones too: their message has to go.
func (r *InfoPanelRepository) All(ctx context.Context) ([]InfoPanel, error) { return r.query(ctx, "") }

// List returns the panels of the organization's installation.
func (r *InfoPanelRepository) List(ctx context.Context, organizationID, installationID int64) ([]InfoPanel, error) {
	return r.query(ctx, ` WHERE i.organization_id=$1 AND i.id=$2`, organizationID, installationID)
}

// Get reads one panel again; ok is false when it does not exist.
func (r *InfoPanelRepository) Get(ctx context.Context, installationID int64, key string) (p InfoPanel, ok bool, err error) {
	list, err := r.query(ctx, ` WHERE i.id=$1 AND p.panel_key=$2`, installationID, key)
	if err != nil || len(list) == 0 {
		return p, false, err
	}
	return list[0], true, nil
}

// Save writes one panel of the organization's installation; pgx.ErrNoRows when it is not theirs.
func (r *InfoPanelRepository) Save(ctx context.Context, organizationID, installationID int64, key string, enabled bool, channelID string, content json.RawMessage) error {
	tag, err := r.pool.Exec(ctx, `INSERT INTO installation_info_panels(installation_id,panel_key,enabled,channel_id,content)
SELECT i.id,$3,$4,$5,$6::jsonb FROM installations i WHERE i.organization_id=$1 AND i.id=$2
ON CONFLICT (installation_id,panel_key) DO UPDATE SET enabled=EXCLUDED.enabled, channel_id=EXCLUDED.channel_id, content=EXCLUDED.content, updated_at=NOW()`,
		organizationID, installationID, key, enabled, channelID, string(content))
	if err != nil {
		return fmt.Errorf("save info panel: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

// Messages are the recorded panel messages of a guild, by "<panel key>|<channel id>".
func (r *InfoPanelRepository) Messages(ctx context.Context, guildRowID int64) (map[string]string, error) {
	rows, err := r.pool.Query(ctx, `SELECT route_key||'|'||channel_id, message_id FROM guild_route_panels WHERE guild_id=$1 AND route_key LIKE 'INFO:%'`, guildRowID)
	if err != nil {
		return nil, fmt.Errorf("list info panel messages: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var key, message string
		if err := rows.Scan(&key, &message); err != nil {
			return nil, err
		}
		out[key] = message
	}
	return out, rows.Err()
}

// ServerMapKey is the DayZ map the owner set for a server, "" when none is set.
func (r *InfoPanelRepository) ServerMapKey(ctx context.Context, guildRowID, serverID int64) (string, error) {
	var key string
	err := r.pool.QueryRow(ctx, `SELECT s.map_key FROM installations i
JOIN discord_guild_connections c ON c.id=i.discord_guild_connection_id AND c.organization_id=i.organization_id AND c.guild_id=$1
JOIN shop_delivery_settings s ON s.installation_id=i.id AND s.organization_id=i.organization_id
WHERE i.game_server_id=$2 AND s.map_key IS NOT NULL ORDER BY i.id LIMIT 1`, guildRowID, serverID).Scan(&key)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return key, err
}
