package database

// RankRolesSQL (migration 0166, docs/RANK_ROLES.md): Discord roles that show a player's Ranked tier.
// Three new tables; nothing that exists is changed. A tier is never the truth here: tier and role_id
// of a member are what was last put right in Discord, compared with the ranked awards each time.
const RankRolesSQL = `
CREATE TABLE IF NOT EXISTS rank_role_settings (
    guild_id BIGINT PRIMARY KEY REFERENCES guilds(id) ON DELETE CASCADE,
    server_id BIGINT NOT NULL REFERENCES game_servers(id) ON DELETE CASCADE,
    enabled BOOLEAN NOT NULL DEFAULT FALSE,
    strays INT NOT NULL DEFAULT 0,
    swept_at TIMESTAMPTZ,
    updated_by TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE TABLE IF NOT EXISTS rank_role_tiers (
    guild_id BIGINT NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    tier TEXT NOT NULL CHECK (tier IN ('ROOKIE','BRONZE','SILVER','GOLD','PLATINUM','DIAMOND','MASTER')),
    role_id TEXT NOT NULL DEFAULT '' CHECK (char_length(role_id) <= 32),
    color INT CHECK (color BETWEEN 1 AND 16777215),
    icon TEXT NOT NULL DEFAULT 'DEFAULT' CHECK (icon IN ('DEFAULT','CUSTOM','NONE')),
    icon_png BYTEA CHECK (octet_length(icon_png) <= 262144),
    PRIMARY KEY (guild_id, tier)
);
CREATE TABLE IF NOT EXISTS rank_role_members (
    guild_id BIGINT NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    discord_user_id TEXT NOT NULL CHECK (char_length(discord_user_id) BETWEEN 1 AND 32),
    tier TEXT NOT NULL DEFAULT 'UNRANKED',
    role_id TEXT NOT NULL DEFAULT '',
    waiting BOOLEAN NOT NULL DEFAULT FALSE,
    checked_at TIMESTAMPTZ,
    retry_at TIMESTAMPTZ,
    attempts INT NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (guild_id, discord_user_id)
);
`
