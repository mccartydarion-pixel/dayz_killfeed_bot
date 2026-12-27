package database

// ChannelModulesSQL (migration 0153, channel expansion) adds installation_channel_modules: which of
// the official faction, recruitment and economy channels (internal/channelmodules) an installation
// has switched on.
//
//   - No row means the channel was never asked for: an installation from before this migration has
//     none, so its setup, repair and channels are exactly what they were.
//   - The Discord channel itself is not stored here. It is the installation_channel_routes row of
//     the type's route key, like every other channel.
//   - panel_version is the version of the panel last put up, so an outdated one can be reported.
//
// Additive only: one new table. The foreign key takes a SHARE ROW EXCLUSIVE lock on installations
// for this migration's transaction (milliseconds).
const ChannelModulesSQL = `
CREATE TABLE IF NOT EXISTS installation_channel_modules (
    installation_id BIGINT NOT NULL REFERENCES installations(id) ON DELETE CASCADE,
    channel_type TEXT NOT NULL,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    panel_version INTEGER NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_by TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (installation_id, channel_type)
);`
