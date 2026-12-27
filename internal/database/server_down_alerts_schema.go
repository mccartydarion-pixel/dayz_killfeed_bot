package database

// ServerDownAlertsSQL (migration 0162, docs/SERVER_DOWN_ALERT.md): the open server-down alert of a
// game server, so a restarted bot goes on with it instead of posting it again. One row while an
// alert is open, deleted when the server is back. messages is the list of posted Discord messages:
// [{"channel","message","staff"}]. A new table: nothing that exists is changed.
const ServerDownAlertsSQL = `
CREATE TABLE IF NOT EXISTS server_down_alerts (
    server_id BIGINT PRIMARY KEY REFERENCES game_servers(id) ON DELETE CASCADE,
    down_since TIMESTAMPTZ NOT NULL,
    messages JSONB NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(messages) = 'array'),
    alerted_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
`
