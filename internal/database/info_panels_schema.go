package database

// InfoPanelsSQL (migration 0163, docs/INFO_PANELS.md): the information panels an owner wrote for
// their Discord server. One row per installation and panel; no row means the panel was never used.
// The posted message is recorded in guild_route_panels like every other panel. A new table: nothing
// that exists is changed.
const InfoPanelsSQL = `
CREATE TABLE IF NOT EXISTS installation_info_panels (
    installation_id BIGINT NOT NULL REFERENCES installations(id) ON DELETE CASCADE,
    panel_key TEXT NOT NULL CHECK (char_length(panel_key) BETWEEN 1 AND 40),
    enabled BOOLEAN NOT NULL DEFAULT FALSE,
    channel_id TEXT NOT NULL DEFAULT '' CHECK (char_length(channel_id) <= 32),
    content JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (installation_id, panel_key),
    CHECK (NOT enabled OR channel_id <> '')
);
`
