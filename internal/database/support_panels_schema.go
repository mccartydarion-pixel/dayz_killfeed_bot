package database

// SupportPanelsSQL (migration 0160, docs/SUPPORT_TICKETS.md "The support channel"): the public support
// channel of a Discord server that takes tickets. One row per Discord server, written when its panel
// is first attempted. shown is what the posted message says, so it is edited only when that changes.
// check_after is the lease of a running attempt, the next retry, or the next look at whether the
// channel still exists. A new table: nothing that exists is changed.
const SupportPanelsSQL = `
CREATE TABLE IF NOT EXISTS support_panels (
    guild_id BIGINT PRIMARY KEY REFERENCES guilds(id) ON DELETE CASCADE,
    channel_id TEXT CHECK (channel_id IS NULL OR char_length(channel_id) BETWEEN 1 AND 32),
    message_id TEXT CHECK (message_id IS NULL OR char_length(message_id) BETWEEN 1 AND 32),
    shown TEXT NOT NULL DEFAULT '',
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    check_after TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
`
